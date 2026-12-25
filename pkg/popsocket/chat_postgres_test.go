package popsocket

import (
	"strconv"
	"testing"
	"time"

	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"google.golang.org/protobuf/proto"
)

func newChatPostgres(t *testing.T) (*PopSocket, func(int32) *Client) {
	t.Helper()
	pool, _, cache := newConvosPostgres(t)
	if _, err := pool.Exec(t.Context(), `TRUNCATE "Conversation" CASCADE`); err != nil {
		t.Fatal(err)
	}
	logger, _ := newTestLogger()
	p := &PopSocket{
		logger: logger, Valkey: cache, clients: make(map[int32]map[string]client),
		MessageService: NewMessageService(NewMessageStore(cache, pool)),
	}
	conns := 0
	return p, func(id int32) *Client {
		conns++
		c := newClient(t.Context(), strconv.Itoa(conns), nil)
		c.UserID = id
		if p.clients[id] == nil {
			p.clients[id] = make(map[string]client)
		}
		p.clients[id][c.connID] = c
		return c
	}
}

func textTo(to int32, convid, content string) []byte {
	return toWireFormat(&ipc.Message{
		Convid: convid, To: to, Content: &content,
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})
}

func TestMessagesCannotLookLikeEvents(t *testing.T) {
	p, connect := newChatPostgres(t)
	a, b := connect(1), connect(2)
	event := "\b\x02\x1a\x04\n\x02\b\x01" // CONVERSATIONS, with one of user 1

	// Ends the event's nested message early, so the rest is read as an event.
	p.handleMessages(t.Context(), a, textTo(2, "", "\f"+event+"\f"))
	if len(b.send) != 0 {
		t.Error("delivered content that decodes as an event")
	}

	// Not an event to Go, because of the invalid UTF-8. Browsers accept it.
	forged := append([]byte("\b\x02\x1a\x05\x0a\x03\x32\x01\xff"), textTo(2, "", "")...)
	p.handleMessages(t.Context(), a, forged)
	if len(b.send) != 1 {
		t.Fatal("message wasn't delivered")
	}
	msg := &ipc.Message{}
	if err := proto.Unmarshal(<-b.send, msg); err != nil || len(msg.ProtoReflect().GetUnknown()) != 0 {
		t.Errorf("forwarded unknown fields: %v, %v", msg, err)
	}
}
