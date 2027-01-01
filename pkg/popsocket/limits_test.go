package popsocket

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"github.com/sonastea/popsocket/pkg/testutil"
	"google.golang.org/protobuf/proto"
)

func TestRateLimiter(t *testing.T) {
	now := time.Now()
	limiter := newRateLimiter[int32](10, 5)
	for i := range 5 {
		if wait := limiter.take(1, now); wait != 0 {
			t.Fatalf("action %d of the burst waits %v", i, wait)
		}
	}
	for i := 1; i <= 3; i++ {
		if wait, want := limiter.take(1, now), time.Duration(i)*100*time.Millisecond; wait != want {
			t.Errorf("wait = %v, want %v", wait, want)
		}
	}
	if wait := limiter.take(2, now); wait != 0 {
		t.Errorf("somebody else waits %v", wait)
	}
	if limiter.allow(1, now) || limiter.allow(1, now.Add(300*time.Millisecond)) {
		t.Error("allowed more than the limit")
	}
	if !limiter.allow(1, now.Add(400*time.Millisecond)) {
		t.Error("what isn't allowed counts too")
	}
	// Doesn't remember everyone who ever connected.
	limiter.take(3, now.Add(time.Hour))
	if len(limiter.used) != 1 {
		t.Errorf("remembers %d keys, want 1", len(limiter.used))
	}
	if wait := (*rateLimiter[int32])(nil).take(1, now); wait != 0 {
		t.Errorf("without a limiter it waits %v", wait)
	}
}

func TestFloodIsSlowedDownWithoutLosingMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger, logs := newTestLogger()
		limits := newLimits()
		p := &PopSocket{logger: logger, limits: limits}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		tabs := []*Client{{UserID: 1}, {UserID: 1}} // Share the limit
		for i := range 80 {
			if !p.throttle(ctx, limits.messages, tabs[i%2]) {
				t.Fatal("lost a message")
			}
			if i == 29 && time.Since(start) != 0 {
				t.Errorf("a burst of 30 took %v", time.Since(start))
			}
		}
		if got := time.Since(start); got != 10*time.Second {
			t.Errorf("80 messages took %v, want 10s: 30 at once and 5 per second after that", got)
		}
		other := time.Now()
		if !p.throttle(ctx, limits.messages, &Client{UserID: 2}) || time.Since(other) != 0 {
			t.Error("slowed down somebody else")
		}
		if lines := len(splitLines(logs.String())); lines != len(tabs) {
			t.Errorf("logged %d times, want once for each tab", lines)
		}
		if got := strings.Count(logs.String(), `msg="client throttled"`); got != len(tabs) {
			t.Errorf("logged %d times that it's throttled, want once for each tab", got)
		}
		cancel()
		if p.throttle(ctx, limits.messages, tabs[0]) {
			t.Error("kept waiting for a client that isn't allowed anymore")
		}
	})
}

func splitLines(s string) (lines []string) {
	for line := range strings.Lines(s) {
		lines = append(lines, line)
	}
	return lines
}

// Every kind of request has to be limited, not only the ones that are expected.
func TestEveryFrameIsLimited(t *testing.T) {
	content := "hi"
	for name, tt := range map[string]struct {
		limiter func(*limits) *rateLimiter[int32]
		frame   []byte
	}{
		"message": {
			func(l *limits) *rateLimiter[int32] { return l.messages },
			toWireFormat(&ipc.Message{To: 2, Content: &content}),
		},
		"conversations": {
			func(l *limits) *rateLimiter[int32] { return l.convos },
			toWireFormat(&ipc.EventMessage{Event: ipc.EventType_CONVERSATIONS}),
		},
		"connect": {
			func(l *limits) *rateLimiter[int32] { return l.received },
			toWireFormat(&ipc.EventMessage{Event: ipc.EventType_CONNECT}),
		},
		"malformed": {
			func(l *limits) *rateLimiter[int32] { return l.received },
			[]byte("invalid protobuf message"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			logger, _ := newTestLogger()
			// Nothing else is set, so it panics when it gets past the limit.
			p := &PopSocket{logger: logger, limits: newLimits()}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			limiter := tt.limiter(p.limits)
			for limiter.allow(1, time.Now()) {
			}
			before := limiter.used[1]
			p.handleMessages(ctx, &Client{UserID: 1}, tt.frame)
			if !limiter.used[1].After(before) {
				t.Error("it isn't counted")
			}
		})
	}
}

func TestConnectionsAreLimitedPerUser(t *testing.T) {
	p, dial := startSocketServer(t, &stubMessageStore{})
	p.limits = newLimits()
	conns := make([]*websocket.Conn, 0, maxConnections)
	for range maxConnections {
		conns = append(conns, dial(1))
	}
	refused := func() bool {
		r := httptest.NewRequestWithContext(context.WithValue(t.Context(), USER_ID_KEY, int32(1)), http.MethodGet, "/", nil)
		w := httptest.NewRecorder()
		serveWs(p, w, r)
		return w.Code == http.StatusTooManyRequests && w.Header().Get("Retry-After") != ""
	}
	if !refused() {
		t.Fatal("allowed too many connections")
	}
	dial(2) // Others can still connect

	_ = conns[0].Close(websocket.StatusNormalClosure, "")
	for deadline := time.Now().Add(5 * time.Second); refused(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("closing a connection doesn't make place for another")
		}
	}
	// Those requests weren't websockets, and don't count.
	dial(1)
	if !refused() {
		t.Error("allowed too many connections after closing one")
	}
}

func TestConnectingIsLimitedPerSession(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgresql://localhost:5432/popsocket_test")
	secret, err := testutil.SetRandomTestSecretKey()
	if err != nil {
		t.Fatal(err)
	}
	queries := 0
	sm := NewSessionMiddleware(&MockSessionStore{
		FindFunc: func(context.Context, string) (Session, error) {
			queries++
			return Session{Data: SessionData{Passport: Passport{User: User{ID: 1}}}}, nil
		},
		IsValidFunc: func(context.Context, string, int32) (bool, error) { return true, nil },
	})
	handler := sm.ValidateCookie(func(http.ResponseWriter, *http.Request) {})
	connect := func(sid string) int {
		cookie, err := testutil.CreateSignedCookie(sid, secret)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "connect.sid", Value: cookie})
		w := httptest.NewRecorder()
		handler(w, r)
		return w.Code
	}
	for i := range 40 { // More tabs than somebody can have, all at once
		if code := connect("busy"); code != http.StatusOK {
			t.Fatalf("connection %d: status %d", i, code)
		}
	}
	before := queries
	for range 20 {
		connect("busy")
	}
	if code := connect("busy"); code != http.StatusTooManyRequests {
		t.Errorf("status %d, want %d", code, http.StatusTooManyRequests)
	}
	if got := queries - before; got > 1 { // One can be allowed if a second passed
		t.Errorf("refused connections made %d queries", got)
	}
	if code := connect("other " + strconv.Itoa(1)); code != http.StatusOK {
		t.Errorf("status %d for another session", code)
	}
}

// A person with a lot of tabs doesn't notice any of it when the server restarts.
func TestLimitsAllowReconnectingWithEveryTab(t *testing.T) {
	p, dial := startSocketServer(t, &stubMessageStore{convos: &ipc.ContentConversationsResponse{}})
	p.limits = newLimits()
	start := time.Now()
	for range maxConnections {
		conn := dial(1)
		writeProto(t, conn, &ipc.EventMessage{Event: ipc.EventType_CONNECT})
		writeProto(t, conn, &ipc.EventMessage{Event: ipc.EventType_CONVERSATIONS})
		readFrame(t, conn)
		var event ipc.EventMessage
		if err := proto.Unmarshal(readFrame(t, conn), &event); err != nil || event.GetRespConvos() == nil {
			t.Fatalf("%v, %v", &event, err)
		}
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("took %v", took)
	}
}
