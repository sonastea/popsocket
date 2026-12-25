package popsocket

import (
	"context"
	"strconv"
	"sync"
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

func TestFirstMessagesShareAConversation(t *testing.T) {
	p, connect := newChatPostgres(t)
	a, b := connect(1), connect(2)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { p.handleMessages(t.Context(), a, textTo(2, "", "hi")) })
		wg.Go(func() { p.handleMessages(t.Context(), b, textTo(1, "", "hey")) })
	}
	wg.Wait()
	convos, err := p.messageStore.Convos(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(convos.Conversations) != 1 || len(convos.Conversations[0].Messages) != 16 {
		t.Errorf("got %d conversations, want 1 with 16 messages", len(convos.Conversations))
	}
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

// Somebody else starts the conversation between looking for it and creating it.
func TestFirstMessageWaitsForConversationBeingStarted(t *testing.T) {
	pool, _, _ := newConvosPostgres(t)
	if _, err := pool.Exec(t.Context(), `TRUNCATE "Conversation" CASCADE`); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock(1, 2)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `
		INSERT INTO "Conversation" (id, convid) VALUES (42, 'theirs');
		INSERT INTO "_ConversationToUser" VALUES (42, 1), (42, 2)`); err != nil {
		t.Fatal(err)
	}
	msg := saveTestMessage("")
	msg.From, msg.To = 2, 1
	done := make(chan error, 1)
	go func() {
		_, err := NewMessageStore(nil, pool).Save(t.Context(), msg)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("didn't wait, and started %q: %v", msg.Convid, err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || msg.Convid != "theirs" {
		t.Errorf("Save used conversation %q, %v, want theirs", msg.Convid, err)
	}
}

func TestFirstMessageIsNotSentToAGroup(t *testing.T) {
	pool, _, _ := newConvosPostgres(t)
	if _, err := pool.Exec(t.Context(), `
		TRUNCATE "Conversation" CASCADE;
		INSERT INTO "Conversation" (id, convid) VALUES (42, 'group'), (43, 'notes');
		INSERT INTO "_ConversationToUser" VALUES (42, 1), (42, 2), (42, 3), (43, 1)`); err != nil {
		t.Fatal(err)
	}
	store := NewMessageStore(nil, pool)
	msg := saveTestMessage("")
	if _, err := store.Save(t.Context(), msg); err != nil || msg.Convid == "group" || msg.Convid == "notes" {
		t.Errorf("Save used conversation %q, %v, want one of the two of them", msg.Convid, err)
	}
	note := saveTestMessage("")
	note.To, note.FromSelf = 1, true
	if _, err := store.Save(t.Context(), note); err != nil || note.Convid != "notes" {
		t.Errorf("Save used conversation %q, %v for a note, want notes", note.Convid, err)
	}
}
