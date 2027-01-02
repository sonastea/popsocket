package popsocket

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"google.golang.org/protobuf/proto"
)

// receivedMessages returns the messages that are waiting for a client, and drops
// everything else.
func receivedMessages(t *testing.T, c *Client) []*ipc.Message {
	t.Helper()
	var messages []*ipc.Message
	for len(c.send) > 0 {
		data := <-c.send
		if hasEventField(data) {
			continue
		}
		msg := &ipc.Message{}
		if err := proto.Unmarshal(data, msg); err != nil {
			t.Fatal(err)
		}
		messages = append(messages, msg)
	}
	return messages
}

func textWithID(to int32, convid, content, clientID string) []byte {
	return toWireFormat(&ipc.Message{Convid: convid, To: to, Content: &content, ClientId: &clientID})
}

// Trying again is for when nobody heard whether it was saved.
func TestSendingAgainSavesOnce(t *testing.T) {
	for name, to := range map[string]int32{"to somebody": 2, "note": 1} {
		t.Run(name, func(t *testing.T) {
			p, connect := newChatPostgres(t)
			phone, laptop, recipient := connect(1), connect(1), connect(2)
			id := uuid.NewString()
			p.handleMessages(t.Context(), phone, textWithID(to, "", "hi", id))
			first := receivedMessages(t, phone)
			if len(first) != 1 || first[0].GetClientId() != id {
				t.Fatalf("got %v, want the message with its client id", first)
			}
			receivedMessages(t, laptop)
			receivedMessages(t, recipient)

			// They can know which conversation it's in by now.
			for _, convid := range []string{"", first[0].Convid} {
				p.handleMessages(t.Context(), phone, textWithID(to, convid, "hi", id))
				again := receivedMessages(t, phone)
				if len(again) != 1 || !proto.Equal(again[0], first[0]) {
					t.Errorf("got %v, want what was saved: %v", again, first[0])
				}
				if len(laptop.send) != 0 || len(recipient.send) != 0 {
					t.Error("others got it again")
				}
			}
			messages := onlyConversation(t, p, 1).Messages
			if len(messages) != 1 || messages[0].GetClientId() != id {
				t.Errorf("inbox has %v, want it once with its client id", messages)
			}
		})
	}
}

func TestSendingAgainAtTheSameTimeSavesOnce(t *testing.T) {
	p, connect := newChatPostgres(t)
	sender, recipient := connect(1), connect(2)
	id := uuid.NewString()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { p.handleMessages(t.Context(), sender, textWithID(2, "", "hi", id)) })
	}
	wg.Wait()
	if got := len(receivedMessages(t, recipient)); got != 1 {
		t.Errorf("recipient got it %d times, want once", got)
	}
	answers := receivedMessages(t, sender)
	if len(answers) != 8 {
		t.Errorf("sender got %d answers, want one for each", len(answers))
	}
	for _, msg := range answers {
		if msg.Id != answers[0].Id {
			t.Errorf("got message %d and %d, want the same one", msg.Id, answers[0].Id)
		}
	}
	if got := len(onlyConversation(t, p, 1).Messages); got != 1 {
		t.Errorf("saved %d, want 1", got)
	}
}

// The id only says which one of their own messages it is.
func TestClientIDIsPerSender(t *testing.T) {
	p, connect := newChatPostgres(t)
	a, b := connect(1), connect(2)
	id := uuid.NewString()
	p.handleMessages(t.Context(), a, textWithID(2, "", "from a", id))
	p.handleMessages(t.Context(), b, textWithID(1, "", "from b", id))
	// The same text is another message with another id, or without one.
	p.handleMessages(t.Context(), a, textWithID(2, "", "from a", uuid.NewString()))
	p.handleMessages(t.Context(), a, textTo(2, "", "from a"))
	p.handleMessages(t.Context(), a, textTo(2, "", "from a"))
	messages := onlyConversation(t, p, 2).Messages
	if len(messages) != 5 {
		t.Fatalf("saved %d, want 5", len(messages))
	}
	for _, msg := range messages {
		if msg.From == 1 && msg.ClientId != nil {
			t.Errorf("inbox of somebody else has the client id of %q", msg.GetContent())
		}
	}
	if messages[1].GetClientId() != id {
		t.Errorf("inbox has %v, want its client id", messages[1])
	}
}

func TestInvalidClientIDIsRejected(t *testing.T) {
	p, connect := newChatPostgres(t)
	sender, recipient := connect(1), connect(2)
	p.handleMessages(t.Context(), sender, textTo(2, "", "first"))
	receivedMessages(t, sender)
	receivedMessages(t, recipient)
	for _, id := range []string{"", "x", strings.Repeat("a", 1000), "\b\x02"} {
		p.handleMessages(t.Context(), sender, textWithID(2, "", "hi", id))
	}
	if len(sender.send) != 0 || len(recipient.send) != 0 {
		t.Error("delivered a message with an invalid client id")
	}
	if got := len(onlyConversation(t, p, 1).Messages); got != 1 {
		t.Errorf("saved %d, want only the first", got)
	}
}

// Somebody who isn't in a conversation doesn't get anything from it.
func TestClientIDDoesNotOpenConversations(t *testing.T) {
	p, connect := newChatPostgres(t)
	sender, stranger := connect(1), connect(3)
	id := uuid.NewString()
	p.handleMessages(t.Context(), sender, textWithID(2, "", "secret", id))
	convid := receivedMessages(t, sender)[0].Convid
	p.handleMessages(t.Context(), stranger, textWithID(2, convid, "let me in", id))
	if len(stranger.send) != 0 || len(sender.send) != 0 {
		t.Error("somebody else's client id was answered")
	}
}

// Messages can come in after what somebody has on the screen.
func TestReadOnlyUpToWhatWasSeen(t *testing.T) {
	p, connect := newChatPostgres(t)
	sender, reader := connect(1), connect(2)
	for _, content := range []string{"1", "2", "3"} {
		p.handleMessages(t.Context(), sender, textTo(2, "", content))
	}
	conv := onlyConversation(t, p, 2)
	for i, want := range []int32{2, 1, 0} {
		receivedMessages(t, sender)
		receivedMessages(t, reader)
		lastID := conv.Messages[i].Id
		p.handleMessages(t.Context(), reader, toWireFormat(&ipc.EventMessage{
			Event: ipc.EventType_MARK_AS_READ,
			Content: &ipc.EventMessage_ReqRead{ReqRead: &ipc.ContentMarkAsRead{
				Convid: conv.Convid, To: 2, From: 1, LastId: lastID,
			}},
		}))
		events := received(t, sender, ipc.EventType_SEEN)
		if len(events) != 1 || events[0].GetSeen().LastId != lastID {
			t.Errorf("sender got %v, want that %d was seen", events, lastID)
		}
		events = received(t, reader, ipc.EventType_MARK_AS_READ)
		if len(events) != 1 || events[0].GetRespRead().Unread != want || events[0].GetRespRead().LastId != lastID {
			t.Errorf("reader got %v, want %d unread", events, want)
		}
		if got := onlyConversation(t, p, 2); got.Unread != want || got.Messages[i].Read != true || i < 2 && got.Messages[i+1].Read {
			t.Errorf("inbox after reading %d has %d unread: %v", i+1, got.Unread, got.Messages)
		}
	}
}

// It can still be saving on one instance when somebody is already connected to another
// one, which has never heard of it.
func TestSendingAgainToAnotherInstance(t *testing.T) {
	ti := newTestInstances(t)
	a, b := ti.start(t), ti.start(t)
	before, after := ti.connect(t, a, 1), ti.connect(t, b, 1)
	recipients := []*Client{ti.connect(t, a, 2), ti.connect(t, b, 2)}
	ti.valkey.Close() // Then it's only in the database.
	id := uuid.NewString()
	var wg sync.WaitGroup
	wg.Go(func() { a.handleMessages(t.Context(), before, textWithID(2, "", "hi", id)) })
	wg.Go(func() { b.handleMessages(t.Context(), after, textWithID(2, "", "hi", id)) })
	wg.Wait()
	time.Sleep(2*catchUpPeriod + catchUpPeriod/2)

	for _, recipient := range recipients {
		if got := receivedMessages(t, recipient); len(got) != 1 {
			t.Errorf("recipient got %v, want it once", got)
		}
	}
	for _, sender := range []*Client{before, after} {
		got := receivedMessages(t, sender)
		if len(got) == 0 {
			t.Fatal("sender never heard that it was saved")
		}
		for _, msg := range got {
			if msg.GetClientId() != id || msg.Id != got[0].Id {
				t.Errorf("sender got %v, want the same message with its client id", msg)
			}
		}
	}
	if got := len(onlyConversation(t, a, 1).Messages); got != 1 {
		t.Errorf("saved %d, want 1", got)
	}
}
