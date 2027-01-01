package popsocket

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"github.com/valkey-io/valkey-go"
	"google.golang.org/protobuf/proto"
)

// stubMessageStore saves nothing, for tests of what happens around the store.
type stubMessageStore struct {
	convos    *ipc.ContentConversationsResponse
	convosErr error
}

func (s *stubMessageStore) Convos(context.Context, int32) (*ipc.ContentConversationsResponse, error) {
	return s.convos, s.convosErr
}

func (*stubMessageStore) Save(_ context.Context, msg *ipc.Message) (*ipc.Message, error) {
	return msg, nil
}

func (*stubMessageStore) UpdateAsRead(_ context.Context, msg *ipc.ContentMarkAsRead) (*ipc.ContentMarkAsReadResponse, ReadUpdate, error) {
	return &ipc.ContentMarkAsReadResponse{Convid: msg.Convid, To: msg.To, Read: true}, ReadUpdate{}, nil
}

func (*stubMessageStore) InConversation(context.Context, string, int32, int32) (bool, error) {
	return true, nil
}

// startSocketServer serves real sockets, for the user in the query of the URL.
func startSocketServer(t *testing.T, store MessageStore) (*PopSocket, func(userID int32) *websocket.Conn) {
	t.Helper()
	logger, _ := newTestLogger()
	cache, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{miniredis.RunT(t).Addr()}, DisableCache: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cache.Close)
	p := &PopSocket{
		logger:         logger,
		Valkey:         cache,
		MessageService: NewMessageService(store),
		SessionMiddleware: NewSessionMiddleware(&MockSessionStore{
			IsValidFunc: func(context.Context, string, int32) (bool, error) { return true, nil },
		}),
		clients:    make(map[int32]map[string]client),
		register:   make(chan *Client),
		unregister: make(chan *Client),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go p.manageConnections(ctx)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.URL.Query().Get("user"))
		serveWs(p, w, r.WithContext(context.WithValue(r.Context(), USER_ID_KEY, int32(id))))
	}))
	t.Cleanup(server.Close)

	return p, func(userID int32) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(t.Context(), server.URL+"?user="+strconv.Itoa(int(userID)), nil)
		if err != nil {
			t.Fatal(err)
		}
		conn.SetReadLimit(-1)
		t.Cleanup(func() { _ = conn.CloseNow() })
		return conn
	}
}

func writeProto(t *testing.T, conn *websocket.Conn, msg proto.Message) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageBinary, toWireFormat(msg)); err != nil {
		t.Fatal(err)
	}
}

func readFrame(t *testing.T, conn *websocket.Conn) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func textMessage(to int32, content string) *ipc.Message {
	return &ipc.Message{Convid: "conversation", To: to, Content: &content, CreatedAt: time.Now().Format(time.RFC3339)}
}

// These used to panic outside of a request, which stops the server for everyone.
func TestMalformedReadDoesNotStopServer(t *testing.T) {
	_, dial := startSocketServer(t, &stubMessageStore{})
	conn := dial(1)
	writeProto(t, conn, &ipc.EventMessage{Event: ipc.EventType_MARK_AS_READ})
	writeProto(t, conn, &ipc.EventMessage{Event: ipc.EventType_CONNECT})
	var reply ipc.EventMessage
	if err := proto.Unmarshal(readFrame(t, conn), &reply); err != nil || reply.Event != ipc.EventType_CONNECT {
		t.Fatalf("reply = %v, %v", &reply, err)
	}
}

func TestConvosErrorMakesClientReconnect(t *testing.T) {
	_, dial := startSocketServer(t, &stubMessageStore{convosErr: errors.New("database unavailable")})
	conn := dial(1)
	writeProto(t, conn, &ipc.EventMessage{Event: ipc.EventType_CONVERSATIONS})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _, err := conn.Read(ctx)
	// kpoppop doesn't connect again after a normal closure.
	if got := websocket.CloseStatus(err); got != websocket.StatusTryAgainLater {
		t.Fatalf("close status = %v (%v), want %v", got, err, websocket.StatusTryAgainLater)
	}
}

// A client that doesn't read anything can't hold up the messages of others.
func TestStuckClientDoesNotBlockOthers(t *testing.T) {
	content := string(make([]byte, 256<<10))
	p, dial := startSocketServer(t, &stubMessageStore{convos: &ipc.ContentConversationsResponse{
		Conversations: []*ipc.Conversation{{Convid: "large", Messages: []*ipc.Message{{Content: &content}}}},
	}})
	stuck, sender, recipient := dial(1), dial(2), dial(3)
	request := toWireFormat(&ipc.EventMessage{Event: ipc.EventType_CONVERSATIONS})
	for range 2000 {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		err := stuck.Write(ctx, websocket.MessageBinary, request)
		cancel()
		if err != nil {
			break // Disconnected, as it should be
		}
	}
	writeProto(t, sender, textMessage(1, "to the stuck client"))
	writeProto(t, sender, textMessage(3, "to somebody else"))
	var got ipc.Message
	if err := proto.Unmarshal(readFrame(t, recipient), &got); err != nil || got.GetContent() != "to somebody else" {
		t.Fatalf("got %v, %v", &got, err)
	}
	// New connections still work, and the stuck one is gone.
	dial(4)
	deadline := time.Now().Add(5 * time.Second)
	for {
		p.mu.RLock()
		_, connected := p.clients[1]
		p.mu.RUnlock()
		if !connected {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("stuck client is still registered")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestMessagesArriveInOrderOncePerTab(t *testing.T) {
	p, dial := startSocketServer(t, &stubMessageStore{})
	sender := dial(1)
	tabs := []*websocket.Conn{sender, dial(1), dial(2), dial(2)}
	// Registering happens right after the handshake.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		p.mu.RLock()
		connected := len(p.clients[1]) + len(p.clients[2])
		p.mu.RUnlock()
		if connected == len(tabs) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d tabs connected", connected, len(tabs))
		}
	}
	const messages = 100
	for i := range messages {
		writeProto(t, sender, textMessage(2, strconv.Itoa(i)))
	}
	for i, tab := range tabs {
		for want := range messages {
			var got ipc.Message
			if err := proto.Unmarshal(readFrame(t, tab), &got); err != nil {
				t.Fatal(err)
			}
			if got.GetContent() != strconv.Itoa(want) {
				t.Fatalf("tab %d got %q, want %d", i, got.GetContent(), want)
			}
		}
	}
}

// sweptSessionStore checks every session at once, like the real one.
type sweptSessionStore struct {
	*MockSessionStore
	invalid func(refs []sessionRef) ([]int, error)
}

func (s *sweptSessionStore) invalidSessions(_ context.Context, refs []sessionRef) ([]int, error) {
	return s.invalid(refs)
}

func TestSweepDisconnectsOnlyInvalidSessions(t *testing.T) {
	p, dial := startSocketServer(t, &stubMessageStore{})
	banned, other := dial(1), dial(2)
	for _, conn := range []*websocket.Conn{banned, other} { // Wait until they're registered
		writeProto(t, conn, &ipc.EventMessage{Event: ipc.EventType_CONNECT})
		readFrame(t, conn)
	}
	err := errors.New("database unavailable")
	store := &sweptSessionStore{invalid: func(refs []sessionRef) ([]int, error) {
		var invalid []int
		for i, ref := range refs {
			if ref.userID == 1 {
				invalid = append(invalid, i)
			}
		}
		return invalid, err
	}}

	p.sweepOnce(t.Context(), store)
	for _, conn := range []*websocket.Conn{banned, other} { // Nobody is disconnected for an error
		writeProto(t, conn, &ipc.EventMessage{Event: ipc.EventType_CONNECT})
		readFrame(t, conn)
	}

	err = nil
	p.sweepOnce(t.Context(), store) // Without the banned client reading, so also without a pong
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, _, err := banned.Read(ctx); err == nil || ctx.Err() != nil {
		t.Errorf("banned client wasn't disconnected: %v", err)
	}
	writeProto(t, other, &ipc.EventMessage{Event: ipc.EventType_CONNECT})
	readFrame(t, other)
}

func TestShutdownAsksClientsToReconnect(t *testing.T) {
	p, dial := startSocketServer(t, &stubMessageStore{})
	conn := dial(1)
	writeProto(t, conn, &ipc.EventMessage{Event: ipc.EventType_CONNECT})
	readFrame(t, conn)
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		p.closeClients(ctx)
	}()
	ctx, cancel := context.WithTimeout(t.Context(), shutdownTimeout)
	defer cancel()
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Errorf("close error = %v, want %v", err, websocket.StatusGoingAway)
	}
	<-closed
	if got := p.totalClients(); got != 0 {
		t.Errorf("%d users are still connected", got)
	}
}

func TestQueueLimitsBytes(t *testing.T) {
	logger, _ := newTestLogger()
	p := &PopSocket{logger: logger}
	c := newClient(t.Context(), "conn", nil)
	p.enqueue(c, make([]byte, maxQueuedBytes+1)) // An inbox can be larger, when nothing else waits
	p.enqueue(c, make([]byte, 1))
	if got := len(c.send); got != 1 {
		t.Errorf("%d messages in the queue, want 1", got)
	}
	if got := c.queued.Load(); got != maxQueuedBytes+1 {
		t.Errorf("%d bytes in the queue, want %d", got, maxQueuedBytes+1)
	}
}

func TestShutdownDoesNotWaitForUnfinishedRequest(t *testing.T) {
	p, dial := startSocketServer(t, &stubMessageStore{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	p.httpServer = &http.Server{Addr: addr, Handler: http.NewServeMux()}
	client := dial(1)
	writeProto(t, client, &ipc.EventMessage{Event: ipc.EventType_CONNECT})
	readFrame(t, client)

	// Start manages connections as well, which is fine for two of them.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = p.Start(ctx) }()
	var unfinished net.Conn
	for unfinished == nil {
		if unfinished, err = net.Dial("tcp", addr); err != nil {
			time.Sleep(time.Millisecond)
		}
	}
	defer unfinished.Close()
	if _, err := unfinished.Write([]byte("GET / HTTP/1.1\r\n")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	cancel()
	readCtx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	if _, _, err := client.Read(readCtx); websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Errorf("close error = %v, want %v", err, websocket.StatusGoingAway)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("asking to reconnect took %v", took)
	}
	unfinished.Close()
	<-stopped
}
