package popsocket

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"github.com/valkey-io/valkey-go"
	"google.golang.org/protobuf/proto"
)

// busyStore delivers a message after convos were read, every time.
type busyStore struct {
	stubMessageStore
	after func(n int)
	saved []*ipc.Message
	reads int
	mu    sync.Mutex
}

func (s *busyStore) Convos(context.Context, int32) (*ipc.ContentConversationsResponse, error) {
	s.mu.Lock()
	msgs := append([]*ipc.Message(nil), s.saved...)
	s.reads++
	n := s.reads
	s.mu.Unlock()
	if s.after != nil {
		s.after(n)
	}
	return &ipc.ContentConversationsResponse{Conversations: []*ipc.Conversation{{Convid: "c", Messages: msgs}}}, nil
}

func TestLastInboxHasEverythingDelivered(t *testing.T) {
	for _, busy := range []int{0, 3, 15} {
		t.Run(strconv.Itoa(busy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testLastInboxHasEverythingDelivered(t, busy) })
		})
	}
}

func testLastInboxHasEverythingDelivered(t *testing.T, busy int) {
	p, c, store := newBusyClient(t, busy)
	p.conversations(t.Context(), c)
	// What kpoppop shows: an inbox replaces everything, a message is added.
	shown := map[string]int{}
	for len(c.send) > 0 {
		data := <-c.send
		var e ipc.EventMessage
		if hasEventField(data) && proto.Unmarshal(data, &e) == nil {
			clear(shown)
			for _, m := range e.GetRespConvos().Conversations[0].Messages {
				shown[m.GetContent()]++
			}
			continue
		}
		var m ipc.Message
		_ = proto.Unmarshal(data, &m)
		shown[m.GetContent()]++
	}
	if len(shown) != busy || c.closing.Load() != nil {
		t.Fatalf("shown = %v, want %d messages", shown, busy)
	}
	if store.reads != busy+1 {
		t.Errorf("read %d times, want %d", store.reads, busy+1)
	}
}

// One that is known to be incomplete would hide the latest messages. The client
// asks again after reconnecting.
func TestIncompleteInboxIsNeverSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, c, _ := newBusyClient(t, 1<<30)
		// It would be disconnected for not reading otherwise.
		inboxes := 0
		go func() {
			for data := range c.send {
				if hasEventField(data) {
					inboxes++
				}
			}
		}()
		start := time.Now()
		p.conversations(t.Context(), c)
		if took := time.Since(start); took != queryTimeout {
			t.Errorf("gave up after %v, want %v", took, queryTimeout)
		}
		close(c.send)
		synctest.Wait()
		if inboxes != 0 {
			t.Errorf("sent %d incomplete inboxes", inboxes)
		}
		if cause := c.closing.Load(); cause == nil || cause.reason != closeConversationsFailed {
			t.Errorf("closing = %v, want it to ask again", cause)
		}
	})
}

// newBusyClient is connected to a store that delivers a message after each of the
// first times that convos are read.
func newBusyClient(t *testing.T, busy int) (*PopSocket, *Client, *busyStore) {
	t.Helper()
	logger, _ := newTestLogger()
	store := &busyStore{}
	p := &PopSocket{logger: logger, MessageService: NewMessageService(store), clients: map[int32]map[string]client{}}
	c := newClient(t.Context(), "conn", nil)
	c.UserID = 1
	p.clients[1] = map[string]client{"conn": c}
	store.after = func(n int) {
		if n > busy {
			return
		}
		m := textMessage(1, strconv.Itoa(n))
		m.From = 2
		store.mu.Lock()
		store.saved = append(store.saved, m)
		store.mu.Unlock()
		p.processRegularMessage(toWireFormat(m), m)
	}
	return p, c, store
}

// savedStore waits between saving a message and delivering it.
type savedStore struct {
	committed, release chan struct{}
	busyStore
}

func (s *savedStore) Save(_ context.Context, m *ipc.Message) (*ipc.Message, error) {
	s.mu.Lock()
	s.saved = append(s.saved, m)
	s.mu.Unlock()
	close(s.committed)
	<-s.release
	return m, nil
}

func TestMessageInInboxIsNotDeliveredAgain(t *testing.T) {
	store := &savedStore{committed: make(chan struct{}), release: make(chan struct{})}
	_, dial := startSocketServer(t, store)
	sender, recipient := dial(1), dial(2)
	writeProto(t, sender, textMessage(2, "hi"))
	<-store.committed
	writeProto(t, recipient, &ipc.EventMessage{Event: ipc.EventType_CONVERSATIONS})
	time.AfterFunc(50*time.Millisecond, func() { close(store.release) })
	shown := 0
	for range 2 { // An inbox replaces everything, a message is added
		data := readFrame(t, recipient)
		if hasEventField(data) {
			var inbox ipc.EventMessage
			if err := proto.Unmarshal(data, &inbox); err != nil {
				t.Fatal(err)
			}
			shown = len(inbox.GetRespConvos().Conversations[0].Messages)
		} else {
			shown++
		}
	}
	if shown != 1 {
		t.Fatalf("the message is shown %d times", shown)
	}
}

func TestCacheIsClearedAfterOutage(t *testing.T) {
	mr := miniredis.RunT(t)
	cache, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{mr.Addr()}, DisableCache: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	logger, _ := newTestLogger()
	p := &PopSocket{logger: logger, Valkey: cache, MessageService: NewMessageService(&stubMessageStore{}), clients: map[int32]map[string]client{}}
	_ = mr.Set(convosKey(2), "inbox without the message")
	mr.SetError("LOADING")
	c := newClient(t.Context(), "conn", nil)
	c.UserID = 1
	p.handleMessages(t.Context(), c, toWireFormat(textMessage(2, "hi")))
	mr.SetError("")
	for deadline := time.Now().Add(5 * time.Second); mr.Exists(convosKey(2)); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("inbox without the message is still cached")
		}
	}
}

// kpoppop doesn't connect again after a normal closure, and wouldn't say that it
// doesn't work anymore.
func TestExpiredSessionIsNotANormalClosure(t *testing.T) {
	for range 20 { // Depends on whether it's cancelled while reading
		store := &savedStore{committed: make(chan struct{}), release: make(chan struct{})}
		p, dial := startSocketServer(t, store)
		conn := dial(1)
		writeProto(t, conn, textMessage(2, "hi"))
		<-store.committed
		p.mu.RLock()
		for _, c := range p.clients[1] {
			c.(*Client).cancel(errSessionExpired)
		}
		p.mu.RUnlock()
		close(store.release)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		var err error
		for err == nil {
			_, _, err = conn.Read(ctx)
		}
		cancel()
		if websocket.CloseStatus(err) == websocket.StatusNormalClosure {
			t.Fatal("closed normally")
		}
	}
}

func TestLargeInboxHasTimeOnSlowConnection(t *testing.T) {
	const size = 12 << 20
	if got, need := sendTimeout(size), size/(400<<10)*time.Second; got < need {
		t.Errorf("sending 12 MB times out after %v, it takes %v at 400 KB/s", got, need)
	}
	if got := sendTimeout(100); got > writeTimeout+time.Second {
		t.Errorf("sending a small message times out after %v", got)
	}

	// Pings can't be sent in the meantime, which doesn't mean it's gone.
	c := &Client{}
	if c.isActive() {
		t.Error("active without doing anything")
	}
	c.writing.Store(true)
	if !c.isActive() {
		t.Error("not active while something is being sent")
	}
}

func TestSlowDownloadIsOnlyCutOffAfterItsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, c, _ := startHeartbeat(t, validSession(true))
		inbox := make([]byte, 12<<20) // Doesn't fit in the buffer of the peer, which doesn't read
		c.send <- inbox
		time.Sleep(sendTimeout(len(inbox)) - time.Second)
		synctest.Wait()
		if ctx.Err() != nil || !c.writing.Load() {
			t.Fatalf("cut off before the timeout: %v", context.Cause(ctx))
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if ctx.Err() == nil || c.writing.Load() {
			t.Error("still connected after the timeout")
		}
	})
}
