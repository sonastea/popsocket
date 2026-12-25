package popsocket

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"github.com/valkey-io/valkey-go"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// eventMessagePool reuses EventMessage probes across parseMessage calls to
// reduce per-message allocations and GC pressure on the hot read path.
var eventMessagePool = sync.Pool{
	New: func() any { return new(ipc.EventMessage) },
}

type MessageType int

const (
	EventMessageType MessageType = iota
	RegularMessageType
)

const ParseEventMessageError = "failed to parse message as EventMessage or RegularMessage"

type ParsedMessage struct {
	EventMessage *ipc.EventMessage
	Message      *ipc.Message
	Type         MessageType
}

// handleMessages is the central hub that parses the received message
// over-wire and delegates it to the logic depending on its type
func (p *PopSocket) handleMessages(ctx context.Context, client client, recv []byte) {
	if p.limits != nil && !p.throttle(ctx, p.limits.received, client) {
		return
	}

	parsed, err := parseMessage(recv)
	if err != nil {
		// Without what it says, messages are private.
		p.LogError("[PARSE ERROR] "+err.Error(), "clientID", client.ID(), "length", len(recv))
		return
	}

	switch parsed.Type {
	case EventMessageType:
		p.processEventMessage(ctx, client, parsed.EventMessage)
		eventMessagePool.Put(parsed.EventMessage)
	case RegularMessageType:
		if p.limits != nil && !p.throttle(ctx, p.limits.messages, client) {
			return
		}
		p.handleRegularMessage(ctx, client, parsed)
	}
}

func (p *PopSocket) handleRegularMessage(ctx context.Context, client client, parsed *ParsedMessage) {
	// Never trust the sender in the message, it could be anyone.
	parsed.Message.From = client.ID()
	parsed.Message.FromSelf = parsed.Message.To == parsed.Message.From
	parsed.Message.Read = false
	sanitizeCreatedAt(parsed.Message)
	sanitizeConvid(parsed.Message)

	// Browsers try to decode what they get as an event first, so nobody can be
	// able to send somebody else a message that looks like one. Unknown fields can
	// be those of an event, and a backspace is the first byte of one.
	parsed.Message.ProtoReflect().SetUnknown(nil)
	if strings.ContainsRune(parsed.Message.GetContent(), '\b') {
		p.LogWarn("Rejected message that can look like an event", "clientID", client.ID())
		return
	}

	// Disconnecting doesn't undo sending it.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	m, err := p.messageStore.Save(saveCtx, parsed.Message)
	// Every message makes the cached convos of both users stale, not only the
	// first one. After saving, so that they can't be cached again without it.
	// Also after an error, it can still have been saved.
	p.delConvosCache(ctx, parsed.Message.To, parsed.Message.From)
	if err != nil {
		p.LogError("Problem saving message: " + err.Error())
		return
	}

	// Not in the background, or messages could arrive in another order.
	p.processRegularMessage(toWireFormat(m), m)
}

func parseMessage(recv []byte) (*ParsedMessage, error) {
	if hasEventField(recv) {
		eventMsg := eventMessagePool.Get().(*ipc.EventMessage)
		eventMsg.Reset()
		if err := proto.Unmarshal(recv, eventMsg); err == nil {
			if eventMsg.Event != ipc.EventType_UNKNOWN_TYPE {
				return &ParsedMessage{
					Type:         EventMessageType,
					EventMessage: eventMsg,
				}, nil
			}
		}
		// Not an event message; recycle the probe for the next caller.
		eventMessagePool.Put(eventMsg)
	}

	regularMsg := &ipc.Message{}
	if err := proto.Unmarshal(recv, regularMsg); err == nil {
		return &ParsedMessage{
			Type:    RegularMessageType,
			Message: regularMsg,
		}, nil
	}

	return nil, errors.New(ParseEventMessageError)
}

// hasEventField checks for EventMessage's field 1 varint without allocating
// nested messages. Message uses a string for field 1, and protobuf fields can
// arrive in any order. The selected decoder still validates the full message.
func hasEventField(recv []byte) bool {
	for len(recv) > 0 {
		num, typ, n := protowire.ConsumeTag(recv)
		if n < 0 {
			return false
		}
		if num == 1 && typ == protowire.VarintType {
			return true
		}
		recv = recv[n:]
		n = protowire.ConsumeFieldValue(num, typ, recv)
		if n < 0 {
			return false
		}
		recv = recv[n:]
	}
	return false
}

// sanitizeCreatedAt ensures regular messages have a reliable and nonspoofed timestamp.
func sanitizeCreatedAt(message *ipc.Message) {
	now := time.Now()
	createdAt, err := time.Parse(time.RFC3339, message.CreatedAt)
	if err != nil {
		Logger().Error(fmt.Sprintf("Failed to parse CreatedAt timestamp: %v", err))
		message.CreatedAt = now.Format(time.RFC3339)
		return
	}

	if createdAt.After(now) {
		message.CreatedAt = now.Format(time.RFC3339)
	}
}

// sanitizeConvid ensures regular messages contain a convid to properly process them.
// A missing one means that a new conversation will be created.
func sanitizeConvid(message *ipc.Message) {
	if message.Convid == "" {
		convid := uuid.New()
		message.Convid = convid.String()
	}
}

func (p *PopSocket) processEventMessage(ctx context.Context, client client, m *ipc.EventMessage) {
	switch m.Event {
	case ipc.EventType_CONNECT:
		p.connect(client)
	case ipc.EventType_CONVERSATIONS:
		if p.limits != nil && !p.throttle(ctx, p.limits.convos, client) {
			return
		}
		p.conversations(ctx, client)
	case ipc.EventType_MARK_AS_READ:
		req := m.GetReqRead()
		if req == nil || client.ID() != req.To {
			return
		}
		p.read(ctx, client, req)
	default:
		p.LogWarn("[UNHANDLED EventMessage]", "event", m.Event.String())
	}
}

func (p *PopSocket) processRegularMessage(send []byte, m *ipc.Message) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	p.delivered(m.To).Add(1)
	if m.From != m.To {
		p.delivered(m.From).Add(1)
	}

	if recipients, ok := p.clients[m.To]; ok {
		for _, client := range recipients {
			p.enqueue(client, send)
		}
	}

	if !m.FromSelf {
		if sender, ok := p.clients[m.From]; ok {
			for _, client := range sender {
				p.enqueue(client, send)
			}
		}
	}
}

// writeEventMessage is a helper function to send an EventMessage to the given user.
func (p *PopSocket) writeEventMessage(client client, msg *ipc.EventMessage) error {
	if msg == nil {
		return fmt.Errorf("marshal error: msg passed is nil")
	}

	encoded, _ := proto.Marshal(msg)
	p.enqueue(client, encoded)

	return nil
}

// connect is the initial check a client properly connected to the websocket server as a user.
func (p *PopSocket) connect(client client) {
	message := &ipc.EventMessage{
		Event: ipc.EventType_CONNECT,
		Content: &ipc.EventMessage_RespConnect{RespConnect: &ipc.ContentConnectResponse{
			Content: `{"id": ` + strconv.Itoa(int(client.ID())) + `}`,
		}},
	}

	if err := p.writeEventMessage(client, message); err != nil {
		p.LogError("connect", "WriteError", err.Error())
	}
}

// conversations calls to the message store to retrieve the user's convos.
func (p *PopSocket) conversations(ctx context.Context, client client) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	const attempts = 3
	var err error
	for attempt := 1; attempt <= attempts; attempt++ {
		delivered := p.delivered(client.ID()).Load()
		var encoded []byte
		if encoded, err = p.encodedConvos(ctx, client.ID()); err != nil {
			break
		}

		// These replace what the client has, including a message that arrived since
		// they were read. Get them again if there is one. Nothing is delivered
		// while holding the lock.
		p.mu.Lock()
		current := attempt == attempts || p.delivered(client.ID()).Load() == delivered
		if current {
			p.enqueue(client, encoded)
		}
		p.mu.Unlock()
		if current {
			return
		}
	}

	if err != nil {
		p.LogError("Error getting client's conversations", "clientID", client.ID(), "error", err)
		// Without a response the client would keep waiting, it asks again when
		// it reconnects.
		if conn := client.Conn(); conn != nil {
			go func() { _ = conn.Close(websocket.StatusTryAgainLater, "Unable to get conversations.") }()
		}
	}
}

// delivered counts messages that were delivered to the user. Some users share a
// counter, which only means that convos are read again when they didn't have to.
func (p *PopSocket) delivered(userID int32) *atomic.Uint64 {
	return &p.deliveries[uint32(userID)%uint32(len(p.deliveries))]
}

// convosEncoder is a MessageStore that has convos in wire-format, which don't
// have to be decoded just to encode them again.
type convosEncoder interface {
	encodedConvos(ctx context.Context, userID int32) ([]byte, error)
}

// encodedConvos returns the EventMessage with the user's convos in wire-format.
func (p *PopSocket) encodedConvos(ctx context.Context, userID int32) ([]byte, error) {
	if store, ok := p.messageStore.(convosEncoder); ok {
		convos, err := store.encodedConvos(ctx, userID)
		if err != nil {
			return nil, err
		}
		return wrapConvos(convos), nil
	}

	convos, err := p.messageStore.Convos(ctx, userID)
	if err != nil {
		return nil, err
	}
	return proto.Marshal(&ipc.EventMessage{
		Event:   ipc.EventType_CONVERSATIONS,
		Content: &ipc.EventMessage_RespConvos{RespConvos: convos},
	})
}

// Field numbers of EventMessage.
const (
	eventField      protowire.Number = 1
	respConvosField protowire.Number = 3
)

// wrapConvos puts an encoded ContentConversationsResponse in an EventMessage.
func wrapConvos(convos []byte) []byte {
	b := make([]byte, 0, len(convos)+16)
	b = protowire.AppendTag(b, eventField, protowire.VarintType)
	b = protowire.AppendVarint(b, uint64(ipc.EventType_CONVERSATIONS))
	b = protowire.AppendTag(b, respConvosField, protowire.BytesType)
	return protowire.AppendBytes(b, convos)
}

// convosKey builds the cache key for a user's convos payload
// ("convos:<id>") without going through fmt.Sprintf's reflection.
func convosKey(userID int32) string {
	return "convos:" + strconv.FormatInt(int64(userID), 10)
}

// convosLeaseKey builds the key of the lease that is needed to cache the convos
// of a user. The braces keep both keys together in a cluster.
func convosLeaseKey(userID int32) string {
	return "lease:{" + convosKey(userID) + "}"
}

// delConvosCache is a helper function that removes the convo:key between two
// users to avoid retrieving stale convos when processing regular messages. Also
// removes the leases, for convos that are being read from before the change.
func (p *PopSocket) delConvosCache(ctx context.Context, to_id int32, from_id int32) {
	// The change is there, even when the client that made it isn't anymore.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cacheTimeout)
	defer cancel()
	cmds := make([]valkey.Completed, 0, 2)
	cmds = append(cmds, p.Valkey.B().Del().Key(convosKey(to_id), convosLeaseKey(to_id)).Build().ToRetryable())
	if from_id != to_id {
		cmds = append(cmds, p.Valkey.B().Del().Key(convosKey(from_id), convosLeaseKey(from_id)).Build().ToRetryable())
	}
	for _, result := range p.Valkey.DoMulti(ctx, cmds...) {
		if err := result.Error(); err != nil {
			p.LogError("Error clearing cached convos", "error", err)
		}
	}
}

// read handles the logic of marking a message as read by calling to
// messageStore.UpdateAsRead and invalidating any cache in case of stale convos.
func (p *PopSocket) read(ctx context.Context, client client, m *ipc.ContentMarkAsRead) {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	result, err := p.messageStore.UpdateAsRead(readCtx, m)
	p.delConvosCache(ctx, m.To, m.From)
	if err != nil {
		p.LogWarn("Error marking messages as read", "clientID", client.ID(), "error", err)
		return
	}

	message := &ipc.EventMessage{
		Event: ipc.EventType_MARK_AS_READ,
		Content: &ipc.EventMessage_RespRead{
			RespRead: result,
		},
	}

	if err := p.writeEventMessage(client, message); err != nil {
		p.LogError("read", "WriteError", err.Error())
	}
}
