package popsocket

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"github.com/sonastea/popsocket/pkg/db"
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
		p.logRejected(ctx, client, errMalformed, slog.Int(messageSizeKey, len(recv)))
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
	// Stores can have a better one, clocks of clients can be wrong.
	parsed.Message.CreatedAt = time.Now().UTC().Format(createdAtFormat)

	// Browsers try to decode what they get as an event first, so nobody can be
	// able to send somebody else a message that looks like one. Unknown fields can
	// be those of an event, and a backspace is the first byte of one.
	parsed.Message.ProtoReflect().SetUnknown(nil)
	if strings.ContainsRune(parsed.Message.GetContent(), '\b') {
		p.logRejected(ctx, client, errLooksLikeEvent)
		return
	}

	// Having none isn't the same as it being empty, and can't be saved.
	if parsed.Message.Content == nil {
		p.logRejected(ctx, client, errInvalidValue)
		return
	}

	to, from := p.savingFor(parsed.Message.To), p.savingFor(client.ID())
	to.Add(1)
	from.Add(1)
	defer func() {
		to.Add(-1)
		from.Add(-1)
	}()

	// Disconnecting doesn't undo sending it.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	m, err := p.messageStore.Save(saveCtx, parsed.Message)
	// Nothing changed when it was rejected. The recipient can be anyone, who would
	// have to get their convos from the database again.
	if errorType := saveRejection(err); errorType != "" {
		p.logRejected(ctx, client, errorType)
		return
	}
	// Every message makes the cached convos of both users stale, not only the
	// first one. After saving, so that they can't be cached again without it.
	// Also after an error, it can still have been saved.
	p.delConvosCache(ctx, parsed.Message.To, parsed.Message.From)
	if err != nil {
		p.clientLogger(client).LogAttrs(ctx, slog.LevelError, "message save failed", ErrorAttr(err))
		return
	}

	// Not in the background, or messages could arrive in another order.
	p.processRegularMessage(p.toWireFormat(ctx, client, m), m)
}

// logRejected is for a message that isn't handled because of what's in it. Never
// with what it says, messages are private.
func (p *PopSocket) logRejected(ctx context.Context, client client, errorType string, attrs ...slog.Attr) {
	p.clientLogger(client).LogAttrs(ctx, slog.LevelWarn, "message rejected",
		append(attrs, slog.String(errorTypeKey, errorType))...)
}

// saveRejection returns the error.type when a message can't be saved because of
// the client, and nothing when it's a failure of the server.
func saveRejection(err error) string {
	switch {
	case errors.Is(err, ErrNotInConversation):
		return errNotInConversation
	case db.IsForeignKeyViolation(err):
		return errUnknownRecipient
	case isInvalidValue(err):
		return errInvalidValue
	default:
		return ""
	}
}

// toWireFormat simply serializes the ipc messages to wire-format in []byte.
func (p *PopSocket) toWireFormat(ctx context.Context, client client, msg proto.Message) []byte {
	b, err := proto.Marshal(msg)
	if err != nil {
		p.clientLogger(client).LogAttrs(ctx, slog.LevelError, "message encode failed", ErrorAttr(err))
		return nil
	}

	return b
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

func (p *PopSocket) processEventMessage(ctx context.Context, client client, m *ipc.EventMessage) {
	switch m.Event {
	case ipc.EventType_CONNECT:
		p.connect(ctx, client)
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
	case ipc.EventType_TYPING:
		if req := m.GetTyping(); req != nil {
			p.typing(ctx, client, req)
		}
	default:
		p.logRejected(ctx, client, errUnsupportedEvent, slog.Any(eventTypeKey, eventTypeValue(m.Event)))
	}
}

// processRegularMessage delivers a message that was saved, also to those who are
// connected to another instance.
func (p *PopSocket) processRegularMessage(send []byte, m *ipc.Message) {
	if p.instances == nil {
		p.deliver(send, m)
		return
	}
	p.instances.publish(messageKind, send, m.To, m.From)
	p.deliverOnce(send, m)
}

// deliver sends a message to everyone it's for that is connected here.
func (p *PopSocket) deliver(send []byte, m *ipc.Message) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	p.delivered(m.To).Add(1)
	if m.From != m.To {
		p.delivered(m.From).Add(1)
	}

	// The sender first, so that they have it before they hear that it was seen.
	if !m.FromSelf {
		if sender, ok := p.clients[m.From]; ok {
			for _, client := range sender {
				p.enqueue(client, send)
			}
		}
	}

	if recipients, ok := p.clients[m.To]; ok {
		for _, client := range recipients {
			p.enqueue(client, send)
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
func (p *PopSocket) connect(ctx context.Context, client client) {
	message := &ipc.EventMessage{
		Event: ipc.EventType_CONNECT,
		Content: &ipc.EventMessage_RespConnect{RespConnect: &ipc.ContentConnectResponse{
			Content: `{"id": ` + strconv.Itoa(int(client.ID())) + `}`,
		}},
	}

	if err := p.writeEventMessage(client, message); err != nil {
		p.clientLogger(client).LogAttrs(ctx, slog.LevelError, "connect response failed", ErrorAttr(err))
	}
}

// maxConvosRetryDelay is the longest to wait before getting convos again, when a
// message came in while they were read.
const maxConvosRetryDelay = 250 * time.Millisecond

// conversations calls to the message store to retrieve the user's convos.
func (p *PopSocket) conversations(ctx context.Context, client client) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	err := p.sendConvos(ctx, client.ID(), func(encoded []byte) { p.enqueue(client, encoded) })
	if err == nil {
		return
	}

	p.clientLogger(client).LogAttrs(ctx, failureLevel(err, slog.LevelError), "conversations load failed", ErrorAttr(err))
	p.noteClosing(ctx, client, closeConversationsFailed, nil)
	// Without a response the client would keep waiting, it asks again when
	// it reconnects.
	if conn := client.Conn(); conn != nil {
		go func() { _ = conn.Close(websocket.StatusTryAgainLater, "Unable to get conversations.") }()
	}
}

// sendConvos calls send with the convos of the user, while holding the lock. It gets
// them again until nothing changed in the meantime.
func (p *PopSocket) sendConvos(ctx context.Context, userID int32, send func(encoded []byte)) error {
	for attempt := 1; ; attempt++ {
		delivered := p.delivered(userID).Load()
		encoded, err := p.encodedConvos(ctx, userID)
		if err != nil {
			return err
		}

		// These replace what the client has, including a message that arrived since
		// they were read. One that is about to arrive would show twice. Get them
		// again in both cases. Nothing is delivered while holding the lock.
		p.mu.Lock()
		current := p.delivered(userID).Load() == delivered && p.savingFor(userID).Load() == 0
		if current {
			send(encoded)
		}
		p.mu.Unlock()
		if current {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("messages kept coming in: %w", ctx.Err())
		case <-time.After(min(time.Duration(attempt)*5*time.Millisecond, maxConvosRetryDelay)):
		}
	}
}

// delivered counts messages that were delivered to the user. Some users share a
// counter, which only means that convos are read again when they didn't have to.
func (p *PopSocket) delivered(userID int32) *atomic.Uint64 {
	return &p.deliveries[uint32(userID)%uint32(len(p.deliveries))]
}

// savingFor counts messages to or from the user that are being saved, shared in
// the same way.
func (p *PopSocket) savingFor(userID int32) *atomic.Int64 {
	return &p.saving[uint32(userID)%uint32(len(p.saving))]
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
	if p.instances != nil {
		return // Nothing is cached.
	}
	// The change is there, even when the client that made it isn't anymore.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cacheTimeout)
	defer cancel()
	cmds := make([]valkey.Completed, 0, 2)
	cmds = append(cmds, p.Valkey.B().Del().Key(convosKey(to_id), convosLeaseKey(to_id)).Build().ToRetryable())
	if from_id != to_id {
		cmds = append(cmds, p.Valkey.B().Del().Key(convosKey(from_id), convosLeaseKey(from_id)).Build().ToRetryable())
	}
	for i, result := range p.Valkey.DoMulti(ctx, cmds...) {
		if err := result.Error(); err != nil {
			userID := []int32{to_id, from_id}[i]
			logger, ok := loggerFrom(ctx)
			if !ok {
				logger = p.log().With(userIDAttr(userID))
			}
			logger.LogAttrs(ctx, slog.LevelWarn, "conversations cache clear failed", ErrorAttr(err))
			p.clearConvosLater(userID)
		}
	}
}

// read handles the logic of marking a message as read by calling to
// messageStore.UpdateAsRead and invalidating the cache of stale convos.
func (p *PopSocket) read(ctx context.Context, client client, m *ipc.ContentMarkAsRead) {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	result, update, err := p.messageStore.UpdateAsRead(readCtx, m)
	// Only when something changed, or can have: anyone can be in the request, who
	// would have to get their convos from the database again.
	if update.Changed || err != nil && !isInvalidValue(err) {
		p.delConvosCache(ctx, m.To, m.From)
	}
	if err != nil {
		level := slog.LevelError
		if isInvalidValue(err) {
			level = slog.LevelWarn
		}
		p.clientLogger(client).LogAttrs(ctx, level, "mark as read failed", ErrorAttr(err))
		return
	}

	message := &ipc.EventMessage{
		Event: ipc.EventType_MARK_AS_READ,
		Content: &ipc.EventMessage_RespRead{
			RespRead: result,
		},
	}

	// All tabs show how many are unread. Conversations that were read before this
	// have to be read again, like for a message.
	read := readUpTo{Reader: client.ID(), Convid: m.Convid, LastID: update.LastRead}
	p.sendState(p.toWireFormat(ctx, client, message), client.ID(), read)

	// Anyone can be in the request, but only who wrote these messages has any that
	// were updated. Notes to yourself are never seen by somebody else.
	if update.LastSeen == 0 || m.From == client.ID() {
		return
	}
	p.sendState(p.toWireFormat(ctx, client, &ipc.EventMessage{
		Event: ipc.EventType_SEEN,
		Content: &ipc.EventMessage_Seen{
			Seen: &ipc.ContentSeen{Convid: m.Convid, By: client.ID(), LastId: update.LastSeen},
		},
	}), m.From, read)
}

// sendState sends an event about messages that were read to all tabs of a user.
func (p *PopSocket) sendState(encoded []byte, userID int32, read readUpTo) {
	// Others don't have to know when nothing changed.
	if p.instances == nil || read.LastID == 0 {
		p.deliverState(encoded, userID)
		return
	}
	p.instances.publishRead(encoded, userID, read)
	p.deliverRead(encoded, userID, read)
}

func (p *PopSocket) deliverState(encoded []byte, userID int32) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	p.delivered(userID).Add(1)
	for _, c := range p.clients[userID] {
		p.enqueue(c, encoded)
	}
}

// typing tells the recipient that the client is typing, or stopped. It's only of
// use right now, so anything that's in the way of that drops it: kpoppop sends it
// again while somebody keeps typing, and hides it when it doesn't come again.
func (p *PopSocket) typing(ctx context.Context, client client, req *ipc.ContentTyping) {
	from := client.ID()
	// Not throttled, that would hold up their messages.
	if req.To == from || p.limits != nil && !p.limits.typing.allow(from, time.Now()) {
		return
	}
	// They can be connected to another instance, which doesn't have to check it again.
	onlyHere := p.instances == nil || p.instances.publishingFails.Load()
	if onlyHere && !p.isConnected(req.To) {
		return
	}

	queryCtx, cancel := context.WithTimeout(ctx, typingTimeout)
	defer cancel()
	ok, err := p.messageStore.InConversation(queryCtx, req.Convid, from, req.To)
	if err != nil {
		p.clientLogger(client).LogAttrs(ctx, failureLevel(err, slog.LevelWarn), "typing check failed", ErrorAttr(err))
		return
	}
	if !ok {
		return
	}

	encoded := p.toWireFormat(ctx, client, &ipc.EventMessage{
		Event: ipc.EventType_TYPING,
		Content: &ipc.EventMessage_Typing{
			Typing: &ipc.ContentTyping{Convid: req.Convid, To: req.To, From: from, Typing: req.Typing},
		},
	})
	if p.instances != nil {
		p.instances.publish(typingKind, encoded, req.To)
	}
	p.deliverTyping(encoded, req.To)
}

func (p *PopSocket) deliverTyping(encoded []byte, userID int32) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, c := range p.clients[userID] {
		p.offer(c, encoded)
	}
}

func (p *PopSocket) isConnected(userID int32) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.clients[userID]) > 0
}
