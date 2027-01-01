package popsocket

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	mock_db "github.com/sonastea/popsocket/internal/mock/db"
	"github.com/sonastea/popsocket/pkg/testutil"
	"github.com/valkey-io/valkey-go"
)

// funcStore is a MessageStore of which a test only writes what it needs.
type funcStore struct {
	stubMessageStore
	save   func(ctx context.Context, msg *ipc.Message) (*ipc.Message, error)
	read   func(ctx context.Context) (*ipc.ContentMarkAsReadResponse, error)
	encode func() ([]byte, error)
}

func (s *funcStore) Save(ctx context.Context, msg *ipc.Message) (*ipc.Message, error) {
	return s.save(ctx, msg)
}

func (s *funcStore) UpdateAsRead(ctx context.Context, _ *ipc.ContentMarkAsRead) (*ipc.ContentMarkAsReadResponse, ReadUpdate, error) {
	result, err := s.read(ctx)
	return result, ReadUpdate{Changed: err == nil}, err
}

func (s *funcStore) encodedConvos(context.Context, int32) ([]byte, error) { return s.encode() }

func newTestCache(t *testing.T) (*miniredis.Miniredis, valkey.Client) {
	t.Helper()
	server := miniredis.RunT(t)
	cache, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{server.Addr()}, DisableCache: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cache.Close)
	return server, cache
}

// waitFor polls for something that happens in the background.
func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func connections(p *PopSocket, userID int32) int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.clients[userID])
}

// fakeBatch has results without rows, and fails at one of them.
type fakeBatch struct {
	pgx.BatchResults
	queries int
	failAt  int
}

type fakeRows struct {
	pgx.Rows
	err error
}

func (fakeRows) Next() bool   { return false }
func (fakeRows) Close()       {}
func (r fakeRows) Err() error { return r.err }

func (b *fakeBatch) Close() error                     { return nil }
func (b *fakeBatch) Exec() (pgconn.CommandTag, error) { return pgconn.CommandTag{}, nil }
func (b *fakeBatch) Query() (pgx.Rows, error) {
	b.queries++
	if b.queries == b.failAt {
		return fakeRows{err: errors.New("connection lost")}, nil
	}
	return fakeRows{}, nil
}

func TestConvosDatabaseErrorIsNotAnEmptyInbox(t *testing.T) {
	for failAt, name := range map[int]string{1: "conversations", 2: "messages", 3: "unread"} {
		t.Run(name, func(t *testing.T) {
			server, cache := newTestCache(t)
			database := mock_db.New(t)
			database.SendBatchFunc = func(context.Context, *pgx.Batch) pgx.BatchResults { return &fakeBatch{failAt: failAt} }
			p := &PopSocket{MessageService: NewMessageService(NewMessageStore(cache, database))}
			if encoded, err := p.encodedConvos(t.Context(), 1); err == nil {
				t.Errorf("encodedConvos() = %q, want an error", encoded)
			}
			if server.Exists(convosKey(1)) {
				t.Error("cached convos that couldn't be read")
			}
		})
	}
}

func TestFullQueueDoesNotBlock(t *testing.T) {
	logger, _ := newTestLogger()
	p := &PopSocket{logger: logger}
	c := newClient(t.Context(), "conn", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range sendQueueSize + 1 {
			p.enqueue(c, []byte("1234"))
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("enqueue waits for a client that doesn't read")
	}
	if got := c.queued.Load(); got != sendQueueSize*4 {
		t.Errorf("%d bytes counted, want the %d in the queue", got, sendQueueSize*4)
	}
}

// hookConn is a connection that breaks when the test wants it to.
type hookConn struct {
	net.Conn
	failWrites *atomic.Bool
	closing    chan struct{} // When set, Close waits for it
}

func (c hookConn) Write(b []byte) (int, error) {
	if c.failWrites != nil && c.failWrites.Load() {
		return 0, errors.New("broken pipe")
	}
	return c.Conn.Write(b)
}

func (c hookConn) Close() error {
	if c.closing != nil {
		<-c.closing
	}
	return c.Conn.Close()
}

type hookListener struct {
	net.Listener
	wrap func(net.Conn) net.Conn
}

func (l hookListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return l.wrap(conn), nil
}

// startHookedServer handles websockets on connections that are wrapped.
func startHookedServer(t *testing.T, wrap func(net.Conn) net.Conn, handler http.HandlerFunc) *websocket.Conn {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.Listener = hookListener{server.Listener, wrap}
	server.Start()
	t.Cleanup(server.Close)
	conn, _, err := websocket.Dial(t.Context(), server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

// The queue is limited by messages as well as by bytes. Closing is in the
// background, as enqueue is called while holding the lock.
func TestFullQueueDisconnectsInBackground(t *testing.T) {
	logger, _ := newTestLogger()
	p := &PopSocket{logger: logger}
	closing := make(chan struct{})
	release := sync.OnceFunc(func() { close(closing) })
	accepted := make(chan *Client, 1)
	peer := startHookedServer(t, func(c net.Conn) net.Conn { return hookConn{Conn: c, closing: closing} },
		func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			accepted <- newClient(r.Context(), "conn", conn) // Without a messageSender
		})
	t.Cleanup(release)
	c := <-accepted

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range sendQueueSize + 1 {
			p.enqueue(c, []byte("1234"))
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("enqueue waits until the connection is closed")
	}
	release()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, _, err := peer.Read(ctx); err == nil || ctx.Err() != nil {
		t.Errorf("client that can't keep up wasn't disconnected: %v", err)
	}
}

func TestSentMessagesLeaveTheQueue(t *testing.T) {
	p, dial := startSocketServer(t, &stubMessageStore{})
	conn := dial(1)
	waitFor(t, "the connection", func() bool { return connections(p, 1) == 1 })
	p.mu.RLock()
	var c *Client
	for _, conn := range p.clients[1] {
		c = conn.(*Client)
	}
	p.mu.RUnlock()
	p.enqueue(c, []byte("message"))
	readFrame(t, conn)
	if c.lastActive.Load() == 0 {
		t.Error("sending didn't make the client active")
	}
	waitFor(t, "the bytes to be subtracted", func() bool { return c.queued.Load() == 0 })

	c.lastActive.Store(0)
	// Nothing is sent for this one.
	if err := conn.Write(t.Context(), websocket.MessageBinary, []byte("invalid protobuf message")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "receiving to make the client active", c.isActive)
}

func TestWriteErrorDisconnects(t *testing.T) {
	logger, _ := newTestLogger()
	p := &PopSocket{logger: logger, unregister: make(chan *Client, 1)}
	var broken atomic.Bool
	startHookedServer(t, func(c net.Conn) net.Conn { return hookConn{Conn: c, failWrites: &broken} },
		func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			c := newClient(r.Context(), "conn", conn)
			ctx, cancel := context.WithCancelCause(context.Background())
			go p.messageReceiver(ctx, c, cancel)
			go p.messageSender(ctx, c)
			broken.Store(true)
			p.enqueue(c, []byte("message"))
		})
	select {
	case <-p.unregister:
	case <-time.After(5 * time.Second):
		t.Fatal("client that nothing can be sent to is still connected")
	}
}

// The next message of a client is only read after the previous one is delivered.
func TestMessageIsDeliveredBeforeTheNext(t *testing.T) {
	logger, _ := newTestLogger()
	_, cache := newTestCache(t)
	p := &PopSocket{logger: logger, Valkey: cache, MessageService: NewMessageService(&stubMessageStore{})}
	done := make(chan struct{})
	p.mu.Lock() // Delivering has to wait for this
	go func() {
		defer close(done)
		p.handleMessages(t.Context(), &Client{UserID: 1}, toWireFormat(textMessage(2, "hi")))
	}()
	select {
	case <-done:
		t.Error("handled a message without waiting until it's delivered")
	case <-time.After(300 * time.Millisecond):
	}
	p.mu.Unlock()
	<-done
}

func TestClientCannotSetFromSelfOrRead(t *testing.T) {
	logger, _ := newTestLogger()
	_, cache := newTestCache(t)
	for _, to := range []int32{1, 2} {
		store := &mockMessageStore{}
		p := &PopSocket{logger: logger, Valkey: cache, MessageService: NewMessageService(store)}
		msg := textMessage(to, "hi")
		msg.From, msg.FromSelf, msg.Read = 9, to != 1, true
		p.handleMessages(t.Context(), &Client{UserID: 1}, toWireFormat(msg))
		if got := store.saved; got.From != 1 || got.FromSelf != (to == 1) || got.Read {
			t.Errorf("to %d: from %d, fromSelf %t, read %t", to, got.From, got.FromSelf, got.Read)
		}
	}
}

func TestPayloadsAreNotLogged(t *testing.T) {
	for name, payload := range map[string][]byte{
		"invalid": []byte("invalid private message"),
		"unhandled": toWireFormat(&ipc.EventMessage{
			Event:   99,
			Content: &ipc.EventMessage_ReqRead{ReqRead: &ipc.ContentMarkAsRead{Convid: "private"}},
		}),
	} {
		t.Run(name, func(t *testing.T) {
			logger, buf := newTestLogger()
			p := &PopSocket{logger: logger}
			p.handleMessages(t.Context(), &Client{UserID: 1}, payload)
			if buf.Len() == 0 || strings.Contains(buf.String(), "private") {
				t.Errorf("logged %q, want a line without the payload", buf.String())
			}
		})
	}
}

// bufferedConn has a buffer like a real socket, net.Pipe doesn't.
type bufferedConn struct {
	net.Conn
	received chan []byte
	closed   chan struct{}
	close    func()
	rest     []byte
}

func newBufferedConn(conn net.Conn) *bufferedConn {
	c := &bufferedConn{Conn: conn, received: make(chan []byte, 1024), closed: make(chan struct{})}
	c.close = sync.OnceFunc(func() { close(c.closed) })
	go func() {
		defer close(c.received)
		for {
			b := make([]byte, 4096)
			n, err := conn.Read(b)
			if n > 0 {
				select {
				case c.received <- b[:n]:
				case <-c.closed:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	return c
}

func (c *bufferedConn) Close() error {
	c.close()
	return c.Conn.Close()
}

func (c *bufferedConn) Read(b []byte) (int, error) {
	if len(c.rest) == 0 {
		rest, ok := <-c.received
		if !ok {
			return 0, io.EOF
		}
		c.rest = rest
	}
	n := copy(b, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

// onceListener accepts a single connection.
type onceListener struct {
	conns chan net.Conn
	done  chan struct{}
	close func()
}

func (l *onceListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *onceListener) Close() error   { l.close(); return nil }
func (l *onceListener) Addr() net.Addr { return &net.TCPAddr{} }

// startHeartbeat connects a client in a synctest bubble, and returns it with the
// peer, which only responds to pings while it's reading. The context ends when
// the client is disconnected.
func startHeartbeat(t *testing.T, store SessionStore) (context.Context, *Client, *websocket.Conn) {
	t.Helper()
	logger, _ := newTestLogger()
	p := &PopSocket{logger: logger, unregister: make(chan *Client, 1), SessionMiddleware: NewSessionMiddleware(store)}
	serverConn, peerConn := net.Pipe()
	done := make(chan struct{})
	listener := &onceListener{conns: make(chan net.Conn, 1), done: done, close: sync.OnceFunc(func() { close(done) })}
	listener.conns <- serverConn
	type connected struct {
		ctx    context.Context
		client *Client
	}
	result := make(chan connected, 1)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		c := newClient(r.Context(), "conn", conn)
		ctx, cancel := context.WithCancelCause(context.Background())
		go p.messageReceiver(ctx, c, cancel)
		go p.messageSender(ctx, c)
		go p.heartbeat(ctx, c, pingPeriod, cancel)
		result <- connected{ctx, c}
	})}
	go func() { _ = server.Serve(listener) }()
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return newBufferedConn(peerConn), nil
	}}
	peer, _, err := websocket.Dial(t.Context(), "http://test", &websocket.DialOptions{HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	got := <-result
	t.Cleanup(func() {
		_ = got.client.conn.CloseNow()
		_ = peer.CloseNow()
		_ = server.Close()
		transport.CloseIdleConnections()
		synctest.Wait()
	})
	return got.ctx, got.client, peer
}

func validSession(valid bool) SessionStore {
	return &MockSessionStore{IsValidFunc: func(context.Context, string, int32) (bool, error) { return valid, nil }}
}

func TestHeartbeatChecksSessionBeforePing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, _, _ := startHeartbeat(t, validSession(false)) // The peer never responds to a ping
		time.Sleep(pingPeriod + time.Second)
		synctest.Wait()
		if got := context.Cause(ctx); !errors.Is(got, errSessionExpired) {
			t.Errorf("cause = %v, want %v", got, errSessionExpired)
		}
	})
}

func TestHeartbeatDisconnectsWithoutPong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, _, _ := startHeartbeat(t, validSession(true))
		time.Sleep(pingPeriod + pingTimeout + time.Second)
		synctest.Wait()
		if ctx.Err() == nil {
			t.Error("client that doesn't respond is still connected")
		}
	})
}

// Saving a message and clearing the cache can take a while, and the pong is only
// read after it.
func TestHeartbeatAcceptsLatePong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, _, peer := startHeartbeat(t, validSession(true))
		time.Sleep(pingPeriod + 20*time.Second)
		peer.CloseRead(t.Context()) // Responds to pings from now on
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if ctx.Err() != nil {
			t.Errorf("client that responded after 20s was disconnected: %v", context.Cause(ctx))
		}
	})
}

func TestHeartbeatKeepsActiveClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, c, _ := startHeartbeat(t, validSession(true))
		time.Sleep(pingPeriod + pingTimeout/2)
		c.setActive() // Busy with messages, without a pong
		time.Sleep(pingTimeout/2 + time.Second)
		synctest.Wait()
		if ctx.Err() != nil {
			t.Fatal("active client was disconnected")
		}
		time.Sleep(pingPeriod + pingTimeout)
		synctest.Wait()
		if ctx.Err() == nil {
			t.Error("client that isn't active anymore is still connected")
		}
	})
}

func TestSweepSessionsRepeats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger, _ := newTestLogger()
		p := &PopSocket{logger: logger, clients: map[int32]map[string]client{
			1: {"conn": &Client{UserID: 1, cancel: func(error) {}}},
		}}
		var sweeps atomic.Int32
		store := &sweptSessionStore{invalid: func([]sessionRef) ([]int, error) {
			sweeps.Add(1)
			return nil, errors.New("database unavailable")
		}}
		ctx, cancel := context.WithCancel(t.Context())
		go p.sweepSessions(ctx, store, time.Second)
		time.Sleep(3*time.Second + time.Millisecond)
		cancel()
		synctest.Wait()
		if got := sweeps.Load(); got != 3 {
			t.Errorf("%d sweeps in 3 periods, want 3", got)
		}
	})
}

// newStartedPopSocket runs Start, which is all that manages the connections.
func newStartedPopSocket(t *testing.T, messages MessageStore, sessions SessionStore) (p *PopSocket, addr string, stopped chan error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr = listener.Addr().String()
	listener.Close()
	logger, _ := newTestLogger()
	_, cache := newTestCache(t)
	p = &PopSocket{
		logger: logger, Valkey: cache,
		MessageService: NewMessageService(messages), SessionMiddleware: NewSessionMiddleware(sessions),
		clients:  make(map[int32]map[string]client),
		register: make(chan *Client), unregister: make(chan *Client),
	}
	p.httpServer = &http.Server{Addr: addr, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveWs(p, w, r.WithContext(context.WithValue(r.Context(), USER_ID_KEY, int32(1))))
	})}
	ctx, cancel := context.WithCancel(context.Background())
	stopped = make(chan error, 1)
	go func() { stopped <- p.Start(ctx) }()
	t.Cleanup(cancel)
	return p, addr, stopped
}

func dialStarted(t *testing.T, p *PopSocket, addr string) *websocket.Conn {
	t.Helper()
	var conn *websocket.Conn
	waitFor(t, "the server", func() (ok bool) {
		var err error
		conn, _, err = websocket.Dial(t.Context(), "ws://"+addr, nil)
		return err == nil
	})
	t.Cleanup(func() { _ = conn.CloseNow() })
	waitFor(t, "the connection", func() bool { return connections(p, 1) == 1 })
	return conn
}

// Takes one sessionCheckPeriod.
func TestStartSweepsSessions(t *testing.T) {
	p, addr, _ := newStartedPopSocket(t, &stubMessageStore{}, &sweptSessionStore{
		MockSessionStore: &MockSessionStore{},
		invalid:          func([]sessionRef) ([]int, error) { return []int{0}, nil },
	})
	conn := dialStarted(t, p, addr)
	ctx, cancel := context.WithTimeout(t.Context(), sessionCheckPeriod+5*time.Second)
	defer cancel()
	if _, _, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
		t.Errorf("banned user is still connected: %v", err)
	}
}

// sameKey sends every handshake with the same key, which websocket.Dial refuses.
type sameKey struct{}

func (sameKey) RoundTrip(r *http.Request) (*http.Response, error) {
	key := r.Header.Get("Sec-WebSocket-Key")
	r = r.Clone(r.Context())
	r.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(make([]byte, 16)))
	response, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		accept := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		response.Header.Set("Sec-WebSocket-Accept", base64.StdEncoding.EncodeToString(accept[:]))
	}
	return response, err
}

func TestSameWebSocketKeyIsAnotherConnection(t *testing.T) {
	logger, _ := newTestLogger()
	p := &PopSocket{
		logger: logger, SessionMiddleware: NewSessionMiddleware(validSession(true)),
		clients: make(map[int32]map[string]client), register: make(chan *Client), unregister: make(chan *Client),
	}
	go p.manageConnections(t.Context())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveWs(p, w, r.WithContext(context.WithValue(r.Context(), USER_ID_KEY, int32(1))))
	}))
	defer server.Close()
	tabs := make([]*websocket.Conn, 0, 2)
	for range 2 {
		conn, _, err := websocket.Dial(t.Context(), server.URL, &websocket.DialOptions{HTTPClient: &http.Client{Transport: sameKey{}}})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.CloseNow() }()
		tabs = append(tabs, conn)
	}
	waitFor(t, "both connections", func() bool { return connections(p, 1) == 2 })

	msg := &ipc.Message{From: 2, To: 1}
	p.processRegularMessage([]byte("both"), msg)
	for i, tab := range tabs {
		if got := readFrame(t, tab); string(got) != "both" {
			t.Errorf("tab %d got %q", i, got)
		}
	}
	_ = tabs[0].Close(websocket.StatusNormalClosure, "")
	waitFor(t, "one to disconnect", func() bool { return connections(p, 1) == 1 })
	p.processRegularMessage([]byte("other"), msg)
	if got := readFrame(t, tabs[1]); string(got) != "other" {
		t.Errorf("remaining tab got %q", got)
	}
}

func TestShutdownWaitsForSave(t *testing.T) {
	saving, release := make(chan struct{}), make(chan struct{})
	var saved atomic.Bool
	p, addr, stopped := newStartedPopSocket(t, &funcStore{save: func(ctx context.Context, msg *ipc.Message) (*ipc.Message, error) {
		close(saving)
		<-release
		saved.Store(ctx.Err() == nil)
		return msg, nil
	}}, validSession(true))
	conn := dialStarted(t, p, addr)
	writeProto(t, conn, textMessage(2, "hi"))
	<-saving
	conn.CloseRead(t.Context()) // Responds when it's asked to close
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-stopped:
		t.Errorf("stopped while saving a message: %v", err)
		close(release)
		return
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("Start() = %v", err)
		}
	case <-time.After(shutdownTimeout + time.Second):
		t.Fatal("didn't stop")
	}
	if !saved.Load() {
		t.Error("stopped before the message was saved")
	}
	if got := p.totalClients(); got != 0 {
		t.Errorf("%d users are still connected", got)
	}
}

// Somebody can cache convos from before the change while it's made. They have to
// be cleared after it, whether or not it worked or the client is still there.
func TestChangesClearTheCacheAfterwards(t *testing.T) {
	read := toWireFormat(&ipc.EventMessage{
		Event:   ipc.EventType_MARK_AS_READ,
		Content: &ipc.EventMessage_ReqRead{ReqRead: &ipc.ContentMarkAsRead{Convid: "conversation", From: 2, To: 1}},
	})
	for name, payload := range map[string][]byte{"save": toWireFormat(textMessage(2, "hi")), "read": read} {
		for _, err := range []error{nil, errors.New("timeout after it was committed")} {
			t.Run(name+"/"+map[bool]string{true: "ok", false: "error"}[err == nil], func(t *testing.T) {
				logger, _ := newTestLogger()
				server, cache := newTestCache(t)
				keys := []string{convosKey(1), convosLeaseKey(1), convosKey(2), convosLeaseKey(2)}
				change := func(ctx context.Context) {
					if ctx.Err() != nil {
						t.Error("the change is cancelled together with the client")
					}
					for _, key := range keys {
						if err := server.Set(key, "stale"); err != nil {
							t.Error(err)
						}
					}
				}
				p := &PopSocket{logger: logger, Valkey: cache, MessageService: NewMessageService(&funcStore{
					save: func(ctx context.Context, msg *ipc.Message) (*ipc.Message, error) {
						change(ctx)
						return msg, err
					},
					read: func(ctx context.Context) (*ipc.ContentMarkAsReadResponse, error) {
						change(ctx)
						return &ipc.ContentMarkAsReadResponse{}, err
					},
				})}
				c := newClient(context.WithValue(t.Context(), USER_ID_KEY, int32(1)), "conn", nil)
				p.clients = map[int32]map[string]client{1: {"conn": c}}
				ctx, cancel := context.WithCancel(t.Context())
				cancel() // Disconnected right after sending it
				p.handleMessages(ctx, c, payload)
				for _, key := range keys {
					if server.Exists(key) {
						t.Errorf("%s wasn't cleared", key)
					}
				}
				if want := map[bool]int{true: 1, false: 0}[err == nil]; len(c.send) != want {
					t.Errorf("%d replies, want %d", len(c.send), want)
				}
			})
		}
	}
}

func TestUpdateAsReadReturnsError(t *testing.T) {
	want := errors.New("database unavailable")
	database := mock_db.New(t)
	database.QueryRowFunc = func(context.Context, string, ...any) pgx.Row {
		return mock_db.RowFunc(func(...any) error { return want })
	}
	if _, _, err := NewMessageStore(nil, database).UpdateAsRead(t.Context(), &ipc.ContentMarkAsRead{}); !errors.Is(err, want) {
		t.Errorf("UpdateAsRead() = %v, want %v", err, want)
	}
}

func TestCacheErrorIsAMiss(t *testing.T) {
	server, cache := newTestCache(t)
	store := NewMessageStore(cache, nil)
	if err := server.Set(convosKey(1), ""); err != nil {
		t.Fatal(err)
	}
	server.SetError("ERR unavailable")
	if cached, lease := store.convosInCache(t.Context(), 1); cached != nil || lease != "" {
		t.Errorf("convosInCache() = %q, %q, want a miss without a lease", cached, lease)
	}
	server.SetError("")
	if cached, _ := store.convosInCache(t.Context(), 1); cached == nil {
		t.Error("cached empty inbox is a miss")
	}
}

func TestReadingCacheDoesNotExtendIt(t *testing.T) {
	server, cache := newTestCache(t)
	if err := server.Set(convosKey(1), ""); err != nil {
		t.Fatal(err)
	}
	server.SetTTL(convosKey(1), time.Minute)
	if cached, _ := NewMessageStore(cache, nil).convosInCache(t.Context(), 1); cached == nil {
		t.Fatal("cached convos are a miss")
	}
	if got := server.TTL(convosKey(1)); got != time.Minute {
		t.Errorf("TTL = %v, want the remaining %v", got, time.Minute)
	}
}

// A connection that breaks while clearing the cache doesn't leave stale convos.
func TestClearingCacheIsRetried(t *testing.T) {
	server := miniredis.RunT(t)
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	var dropped atomic.Bool
	go func() {
		for {
			conn, err := proxy.Accept()
			if err != nil {
				return
			}
			upstream, err := net.Dial("tcp", server.Addr())
			if err != nil {
				conn.Close()
				return
			}
			go func() { _, _ = io.Copy(conn, upstream); conn.Close() }()
			go func() {
				defer conn.Close()
				defer upstream.Close()
				b := make([]byte, 4096)
				for {
					n, err := conn.Read(b)
					if err != nil || bytes.Contains(b[:n], []byte("\r\nDEL\r\n")) && dropped.CompareAndSwap(false, true) {
						return
					}
					if _, err := upstream.Write(b[:n]); err != nil {
						return
					}
				}
			}()
		}
	}()
	cache, err := valkey.NewClient(valkey.ClientOption{
		InitAddress: []string{proxy.Addr().String()}, DisableCache: true,
		ForceSingleClient: true, // Or it finds the address behind the proxy
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	for _, id := range []int32{1, 2} {
		if err := server.Set(convosKey(id), "stale"); err != nil {
			t.Fatal(err)
		}
	}
	logger, _ := newTestLogger()
	(&PopSocket{logger: logger, Valkey: cache}).delConvosCache(t.Context(), 1, 2)
	if !dropped.Load() {
		t.Fatal("the connection wasn't dropped")
	}
	for _, id := range []int32{1, 2} {
		if server.Exists(convosKey(id)) {
			t.Errorf("convos of user %d are still cached", id)
		}
	}
}

func TestValidateCookieRejectsUnsignedCookies(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgresql://localhost:5432/popsocket_test")
	t.Setenv("SESSION_SECRET_KEY", "test-secret")
	if _, err := testutil.SetRandomTestSecretKey(); err != nil {
		t.Fatal(err)
	}
	forged, err := testutil.CreateSignedCookie("sid", "another secret")
	if err != nil {
		t.Fatal(err)
	}
	sm := NewSessionMiddleware(&MockSessionStore{
		FindFunc: func(context.Context, string) (Session, error) {
			return Session{Data: SessionData{Passport: Passport{User: User{ID: 1}}}}, nil
		},
		IsValidFunc: func(context.Context, string, int32) (bool, error) { return true, nil },
	})
	for name, cookie := range map[string]string{"unsigned": "sid", "without signature": "s:sid", "forged": forged} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "connect.sid", Value: cookie})
		w := httptest.NewRecorder()
		sm.ValidateCookie(func(http.ResponseWriter, *http.Request) {
			t.Errorf("%s cookie was accepted", name)
		})(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, w.Code)
		}
	}
}

// The error of a store with encoded convos also makes the client reconnect.
func TestEncodedConvosErrorMakesClientReconnect(t *testing.T) {
	_, dial := startSocketServer(t, &funcStore{encode: func() ([]byte, error) { return nil, errors.New("database unavailable") }})
	conn := dial(1)
	writeProto(t, conn, &ipc.EventMessage{Event: ipc.EventType_CONVERSATIONS})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
		t.Errorf("close error = %v, want %v", err, websocket.StatusTryAgainLater)
	}
}
