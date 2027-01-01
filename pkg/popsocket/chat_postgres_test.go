package popsocket

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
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

func TestSlowClockKeepsOrder(t *testing.T) {
	p, connect := newChatPostgres(t)
	a, b := connect(1), connect(2)
	p.handleMessages(t.Context(), a, textTo(2, "", "question"))
	msg := &ipc.Message{}
	if err := proto.Unmarshal(<-b.send, msg); err != nil {
		t.Fatal(err)
	}
	answer := "answer"
	p.handleMessages(t.Context(), b, toWireFormat(&ipc.Message{
		Convid: msg.Convid, To: 1, Content: &answer,
		CreatedAt: time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339),
	}))
	convos, err := p.messageStore.Convos(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := convos.Conversations[0].Messages[1].GetContent(); got != answer {
		t.Errorf("latest message = %q, want the answer", got)
	}
}

func TestReadReachesOtherTabs(t *testing.T) {
	p, connect := newChatPostgres(t)
	phone, laptop := connect(2), connect(2)
	p.handleMessages(t.Context(), phone, toWireFormat(&ipc.EventMessage{
		Event:   ipc.EventType_MARK_AS_READ,
		Content: &ipc.EventMessage_ReqRead{ReqRead: &ipc.ContentMarkAsRead{Convid: testConvid("x"), To: 2, From: 1}},
	}))
	if len(phone.send) != 1 || len(laptop.send) != 1 {
		t.Errorf("phone got %d, laptop %d, want 1 each", len(phone.send), len(laptop.send))
	}
}

func TestLongMessageIsDelivered(t *testing.T) {
	_, connect := startSocketServer(t, &stubMessageStore{})
	conn := connect(1)
	writeProto(t, conn, textMessage(2, strings.Repeat("안", 340)))
	readFrame(t, conn)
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
	forged = append(forged, toWireFormat(&ipc.Message{Id: 999})...)
	p.handleMessages(t.Context(), a, forged)
	if len(b.send) != 1 {
		t.Fatal("message wasn't delivered")
	}
	msg := &ipc.Message{}
	if err := proto.Unmarshal(<-b.send, msg); err != nil {
		t.Fatal(err)
	}
	// Only has the id that it was saved with.
	if got := msg.ProtoReflect().GetUnknown(); msg.Id == 0 || msg.Id == 999 || len(got) != 0 {
		t.Errorf("forwarded id %d and unknown fields: %q", msg.Id, got)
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
		INSERT INTO "Conversation" (id, convid) VALUES (42, test_convid('theirs'));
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
	if err := <-done; err != nil || msg.Convid != testConvid("theirs") {
		t.Errorf("Save used conversation %q, %v, want theirs", msg.Convid, err)
	}
}

func TestFirstMessageIsNotSentToAGroup(t *testing.T) {
	pool, _, _ := newConvosPostgres(t)
	if _, err := pool.Exec(t.Context(), `
		TRUNCATE "Conversation" CASCADE;
		INSERT INTO "Conversation" (id, convid) VALUES (42, test_convid('group')), (43, test_convid('notes'));
		INSERT INTO "_ConversationToUser" VALUES (42, 1), (42, 2), (42, 3), (43, 1)`); err != nil {
		t.Fatal(err)
	}
	store := NewMessageStore(nil, pool)
	msg := saveTestMessage("")
	if _, err := store.Save(t.Context(), msg); err != nil || msg.Convid == testConvid("group") || msg.Convid == testConvid("notes") {
		t.Errorf("Save used conversation %q, %v, want one of the two of them", msg.Convid, err)
	}
	note := saveTestMessage("")
	note.To, note.FromSelf = 1, true
	if _, err := store.Save(t.Context(), note); err != nil || note.Convid != testConvid("notes") {
		t.Errorf("Save used conversation %q, %v for a note, want notes", note.Convid, err)
	}
}

// Otherwise a tab that is still loading shows messages as unread that aren't.
func TestConversationsIncludeReadMeanwhile(t *testing.T) {
	p, connect := newChatPostgres(t)
	loading, other := connect(1), connect(1)
	reads := 0
	store := &busyStore{after: func(int) {
		if reads++; reads == 1 {
			p.read(t.Context(), other, &ipc.ContentMarkAsRead{Convid: testConvid("x"), To: 1, From: 2})
		}
	}}
	p.MessageService = NewMessageService(store)
	p.conversations(t.Context(), loading)
	if reads != 2 {
		t.Errorf("read conversations %d times, want again after the change", reads)
	}
}

// kpoppop matches messages by their id, so it has to be the same everywhere.
func TestMessagesHaveTheSameIDEverywhere(t *testing.T) {
	p, connect := newChatPostgres(t)
	a, b := connect(1), connect(2)
	p.handleMessages(t.Context(), a, textTo(2, "", "first"))
	p.handleMessages(t.Context(), a, textTo(2, "", "second"))

	ids := make([]int64, 0, 2)
	for range 2 {
		sent, received := &ipc.Message{}, &ipc.Message{}
		if err := proto.Unmarshal(<-a.send, sent); err != nil {
			t.Fatal(err)
		}
		if err := proto.Unmarshal(<-b.send, received); err != nil {
			t.Fatal(err)
		}
		if sent.Id != received.Id {
			t.Errorf("sent %d, received %d", sent.Id, received.Id)
		}
		ids = append(ids, sent.Id)
	}
	if ids[0] <= 0 || ids[1] <= ids[0] {
		t.Errorf("ids = %v, want them to go up", ids)
	}

	for _, state := range []string{"miss", "hit"} {
		convos, err := p.messageStore.Convos(t.Context(), 2)
		if err != nil {
			t.Fatal(err)
		}
		for i, msg := range convos.Conversations[0].Messages {
			if got := msg.Id; got != ids[i] {
				t.Errorf("%s: id of message %d = %d, want %d", state, i, got, ids[i])
			}
		}
	}
}

// Nothing is saved, so it's rejected like any other message that can't be.
func TestMessageWithoutContentIsRejected(t *testing.T) {
	p, connect := newChatPostgres(t)
	logger, buf := newJSONLogger(slog.LevelInfo)
	p.logger = logger
	a, b := connect(1), connect(2)
	if err := p.Valkey.Do(t.Context(), p.Valkey.B().Set().Key(convosKey(2)).Value("").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	p.handleMessages(t.Context(), a, toWireFormat(&ipc.Message{To: 2}))
	if len(a.send) != 0 || len(b.send) != 0 {
		t.Error("it was delivered")
	}
	events := buf.named(t, "message rejected")
	if len(events) != 1 || events[0]["error.type"] != errInvalidValue || len(buf.events(t)) != 1 {
		t.Errorf("logged %s, want only that it's invalid", buf)
	}
	if n, err := p.Valkey.Do(t.Context(), p.Valkey.B().Exists().Key(convosKey(2)).Build()).AsInt64(); err != nil || n != 1 {
		t.Errorf("the cache of the recipient was cleared: %v", err)
	}
}
