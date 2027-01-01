package popsocket

import (
	"testing"

	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"github.com/sonastea/popsocket/pkg/db"
	"google.golang.org/protobuf/proto"
)

// received returns the events of a type that are waiting for a client, and drops
// everything else.
func received(t *testing.T, c *Client, event ipc.EventType) []*ipc.EventMessage {
	t.Helper()
	var events []*ipc.EventMessage
	for len(c.send) > 0 {
		data := <-c.send
		msg := &ipc.EventMessage{}
		if hasEventField(data) && proto.Unmarshal(data, msg) == nil && msg.Event == event {
			events = append(events, msg)
		}
	}
	return events
}

// startChat sends two messages from user 1 to 2, and returns what is in the
// inbox of user 1 since.
func startChat(t *testing.T, p *PopSocket, sender, recipient *Client) *ipc.Conversation {
	t.Helper()
	p.handleMessages(t.Context(), sender, textTo(recipient.ID(), "", "first"))
	p.handleMessages(t.Context(), sender, textTo(recipient.ID(), "", "second"))
	received(t, sender, ipc.EventType_SEEN)
	received(t, recipient, ipc.EventType_SEEN)
	return onlyConversation(t, p, sender.ID())
}

func onlyConversation(t *testing.T, p *PopSocket, userID int32) *ipc.Conversation {
	t.Helper()
	convos, err := p.messageStore.Convos(t.Context(), userID)
	if err != nil {
		t.Fatal(err)
	}
	if len(convos.Conversations) != 1 {
		t.Fatalf("got %d conversations, want 1", len(convos.Conversations))
	}
	return convos.Conversations[0]
}

func markAsRead(t *testing.T, p *PopSocket, c *Client, convid string, from int32) {
	t.Helper()
	p.handleMessages(t.Context(), c, toWireFormat(&ipc.EventMessage{
		Event:   ipc.EventType_MARK_AS_READ,
		Content: &ipc.EventMessage_ReqRead{ReqRead: &ipc.ContentMarkAsRead{Convid: convid, To: c.ID(), From: from}},
	}))
}

func hideSeen(t *testing.T, database db.DB, userID int32) {
	t.Helper()
	if _, err := database.Exec(t.Context(), `UPDATE "User" SET "showSeen" = false WHERE id = $1`, userID); err != nil {
		t.Fatal(err)
	}
}

func chatDB(p *PopSocket) db.DB { return p.messageStore.(*messageStore).db }

func TestSenderHearsThatMessagesWereSeen(t *testing.T) {
	p, connect := newChatPostgres(t)
	phone, laptop, reader, stranger := connect(1), connect(1), connect(2), connect(3)
	conv := startChat(t, p, phone, reader)
	received(t, laptop, ipc.EventType_SEEN)

	markAsRead(t, p, reader, conv.Convid, 1)
	for _, c := range []*Client{phone, laptop} {
		events := received(t, c, ipc.EventType_SEEN)
		if len(events) != 1 {
			t.Fatalf("got %d events, want 1", len(events))
		}
		seen := events[0].GetSeen()
		if seen.Convid != conv.Convid || seen.By != 2 || seen.LastId != conv.Messages[1].Id {
			t.Errorf("got %v, want the latest message seen by 2", seen)
		}
	}
	if len(received(t, reader, ipc.EventType_SEEN)) != 0 || len(stranger.send) != 0 {
		t.Error("somebody else heard about it too")
	}
	for _, msg := range onlyConversation(t, p, 1).Messages {
		if !msg.Read {
			t.Errorf("%q isn't read in the inbox", msg.GetContent())
		}
	}

	// There is nothing new to say about messages that were already read.
	markAsRead(t, p, reader, conv.Convid, 1)
	if len(received(t, phone, ipc.EventType_SEEN)) != 0 {
		t.Error("said it again")
	}
}

// Neither of them can see it when one of them turned it off.
func TestSeenIsHidden(t *testing.T) {
	for name, hiddenBy := range map[string]int32{"sender": 1, "reader": 2} {
		t.Run("by "+name, func(t *testing.T) {
			p, connect := newChatPostgres(t)
			sender, reader := connect(1), connect(2)
			hideSeen(t, chatDB(p), hiddenBy)
			conv := startChat(t, p, sender, reader)
			if got := onlyConversation(t, p, 2).Unread; got != 2 {
				t.Errorf("%d unread, want 2", got)
			}

			markAsRead(t, p, reader, conv.Convid, 1)
			if len(received(t, sender, ipc.EventType_SEEN)) != 0 {
				t.Error("sender heard about it")
			}
			for _, msg := range onlyConversation(t, p, 1).Messages {
				if msg.Read {
					t.Errorf("%q is read in the inbox of the sender", msg.GetContent())
				}
			}

			// Whoever read them still knows, on every device.
			if len(received(t, reader, ipc.EventType_MARK_AS_READ)) != 1 {
				t.Error("reader didn't hear that nothing is unread")
			}
			conv = onlyConversation(t, p, 2)
			if conv.Unread != 0 || !conv.Messages[0].Read || !conv.Messages[1].Read {
				t.Errorf("reader has %v", conv)
			}
		})
	}
}

// The sender in the request can be anyone.
func TestSeenCannotBeForged(t *testing.T) {
	p, connect := newChatPostgres(t)
	sender, reader, stranger := connect(1), connect(2), connect(3)
	conv := startChat(t, p, sender, reader)

	markAsRead(t, p, stranger, conv.Convid, 1)
	markAsRead(t, p, reader, conv.Convid, 3)
	if len(received(t, sender, ipc.EventType_SEEN)) != 0 || len(received(t, stranger, ipc.EventType_SEEN)) != 0 {
		t.Error("heard about messages that weren't seen")
	}
	if got := onlyConversation(t, p, 2).Unread; got != 2 {
		t.Errorf("%d unread, want 2", got)
	}
}

func typingEvent(convid string, to, from int32, typing bool) []byte {
	return toWireFormat(&ipc.EventMessage{
		Event:   ipc.EventType_TYPING,
		Content: &ipc.EventMessage_Typing{Typing: &ipc.ContentTyping{Convid: convid, To: to, From: from, Typing: typing}},
	})
}

func TestTypingReachesTheRecipient(t *testing.T) {
	p, connect := newChatPostgres(t)
	writer, phone, laptop, stranger := connect(1), connect(2), connect(2), connect(3)
	conv := startChat(t, p, writer, phone)
	received(t, laptop, ipc.EventType_TYPING)

	// Who it's from is never what the client says.
	p.handleMessages(t.Context(), writer, typingEvent(conv.Convid, 2, 3, true))
	p.handleMessages(t.Context(), writer, typingEvent(conv.Convid, 2, 3, false))
	for _, c := range []*Client{phone, laptop} {
		events := received(t, c, ipc.EventType_TYPING)
		if len(events) != 2 || !events[0].GetTyping().Typing || events[1].GetTyping().Typing {
			t.Fatalf("got %v, want to hear that they started and stopped", events)
		}
		if got := events[0].GetTyping(); got.From != 1 || got.Convid != conv.Convid {
			t.Errorf("got %v, want it to be from 1", got)
		}
	}

	// Only those who are in a conversation can say it to each other.
	p.handleMessages(t.Context(), stranger, typingEvent(conv.Convid, 2, 1, true))
	p.handleMessages(t.Context(), writer, typingEvent(conv.Convid, 3, 1, true))
	p.handleMessages(t.Context(), writer, typingEvent(testConvid("unknown"), 2, 1, true))
	p.handleMessages(t.Context(), writer, typingEvent("not a uuid", 2, 1, true))
	p.handleMessages(t.Context(), writer, typingEvent(conv.Convid, 1, 1, true))
	p.handleMessages(t.Context(), writer, toWireFormat(&ipc.EventMessage{Event: ipc.EventType_TYPING}))
	for _, c := range []*Client{writer, phone, stranger} {
		if len(received(t, c, ipc.EventType_TYPING)) != 0 {
			t.Errorf("%d heard about it", c.ID())
		}
	}
}

// Anyone can be in a request. When nothing changes, their convos stay cached.
func TestOnlyChangesClearTheCache(t *testing.T) {
	p, connect := newChatPostgres(t)
	sender, reader, stranger := connect(1), connect(2), connect(3)
	conv := startChat(t, p, sender, reader)
	isCached := func(userID int32) bool {
		t.Helper()
		n, err := p.Valkey.Do(t.Context(), p.Valkey.B().Exists().Key(convosKey(userID)).Build()).AsInt64()
		if err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	expectCached := func(what string, want bool) {
		t.Helper()
		for _, id := range []int32{1, 2} {
			if got := isCached(id); got != want {
				t.Errorf("%s: convos of user %d cached = %t, want %t", what, id, got, want)
			}
			onlyConversation(t, p, id) // Caches them again
		}
	}
	onlyConversation(t, p, 1)
	onlyConversation(t, p, 2)

	markAsRead(t, p, stranger, conv.Convid, 1)
	markAsRead(t, p, stranger, conv.Convid, 2)
	markAsRead(t, p, stranger, "not a uuid", 1)
	expectCached("nothing to read", true)
	p.handleMessages(t.Context(), stranger, textTo(1, conv.Convid, "hi"))
	p.handleMessages(t.Context(), stranger, textTo(2, conv.Convid, "hi"))
	expectCached("not in the conversation", true)

	// The reader has fewer unread messages, even if the sender can't know.
	hideSeen(t, chatDB(p), 2)
	markAsRead(t, p, reader, conv.Convid, 1)
	expectCached("read", false)
	markAsRead(t, p, reader, conv.Convid, 1)
	expectCached("already read", true)
	p.handleMessages(t.Context(), sender, textTo(2, conv.Convid, "hi"))
	expectCached("message", false)
}
