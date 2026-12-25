package popsocket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	mock_db "github.com/sonastea/popsocket/internal/mock/db"
	"github.com/sonastea/popsocket/pkg/testutil"
	"github.com/valkey-io/valkey-go"
	"google.golang.org/protobuf/proto"
)

// TestLoadAllowedOrigins loads the env variable `ALLOWED_ORIGINS` and
// sanitizes/returns the set or default values.
func TestLoadAllowedOrigins(t *testing.T) {
	originalAllowedOrigins := os.Getenv("ALLOWED_ORIGINS")
	defer t.Setenv("ALLOWED_ORIGINS", originalAllowedOrigins) // Restore original value after test

	tests := []struct {
		name            string
		allowed         string
		expectedOrigins []string
	}{
		{
			name:            "No ALLOWED_allowed set",
			allowed:         "",
			expectedOrigins: []string{"localhost:3000"},
		},
		{
			name:            "Single origin set",
			allowed:         "example.com",
			expectedOrigins: []string{"example.com"},
		},
		{
			name:            "Multiple allowed set",
			allowed:         "example.com, kpoppop.com, localhost:8080",
			expectedOrigins: []string{"example.com", "kpoppop.com", "localhost:8080"},
		},
		{
			name:            "Origins with extra spaces",
			allowed:         " example.com , kpoppop.com , localhost:8080 ",
			expectedOrigins: []string{"example.com", "kpoppop.com", "localhost:8080"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ALLOWED_ORIGINS", tt.allowed)

			loadAllowedOrigins()

			if !reflect.DeepEqual(AllowedOrigins, tt.expectedOrigins) {
				t.Errorf("Expected AllowedOrigins to be %v, got %v", tt.expectedOrigins, AllowedOrigins)
			}
		})
	}
}

// TestLoggingFunctions calls PopSocket's methods which are wrappers
// of slog's logging methods.
func TestLoggingFunctions(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgresql://localhost:5432/popsocket_test")
	t.Setenv("SESSION_SECRET_KEY", "test-secret")
	s := miniredis.RunT(t)
	defer s.Close()

	t.Setenv("REDIS_URL", s.Addr())

	valkey, err := NewValkeyClient(valkey.ClientOption{DisableCache: true})
	if err != nil {
		t.Fatalf("Expected new valkey client, got %s", err)
	}

	ps, err := New(valkey)
	if err != nil {
		t.Fatalf("New PopSocket failed: %v", err)
	}

	tests := []struct {
		log      func(msg string, args ...any)
		name     string
		logLevel slog.Level
	}{
		{name: "LogDebug", log: ps.LogDebug, logLevel: slog.LevelDebug},
		{name: "LogInfo", log: ps.LogInfo, logLevel: slog.LevelInfo},
		{name: "LogError", log: ps.LogError, logLevel: slog.LevelError},
		{name: "LogWarn", log: ps.LogWarn, logLevel: slog.LevelWarn},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				buf      strings.Builder
				logEntry map[string]interface{}
			)

			ps.logger = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			tt.log("test", "foo", "bar")

			err := json.Unmarshal([]byte(buf.String()), &logEntry)
			if err != nil {
				t.Fatalf("Failed to parse JSON log output: %v", err)
			}

			if logEntry["level"] != tt.logLevel.String() {
				t.Errorf("Expected log level %s, but got: %s", tt.logLevel, logEntry["level"])
			}
			if logEntry["msg"] != "test" {
				t.Errorf("Expected message 'Test message', but got: %s", logEntry["msg"])
			}
			if logEntry["foo"] != "bar" {
				t.Errorf("Expected 'key' field to be 'value', but got: %s", logEntry["key"])
			}
		})
	}
}

// TestNew ensures New() returns a valid PopSocket instance.
func TestNew(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgresql://localhost:5432/popsocket_test")
	t.Setenv("SESSION_SECRET_KEY", "test-secret")
	s := miniredis.RunT(t)
	defer s.Close()

	t.Setenv("REDIS_URL", s.Addr())
	valkey, err := NewValkeyClient(valkey.ClientOption{DisableCache: true})
	if err != nil {
		t.Fatalf("Expected new valkey client, got %s", err)
	}

	ps, err := New(valkey)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	if ps == nil {
		t.Fatal("New() returned nil PopSocket")
	}

	if ps.clients == nil {
		t.Error("clients map not initialized")
	}

	if ps.httpServer == nil {
		t.Error("httpServer not initialized")
	}

	if ps.logger == nil {
		t.Error("logger not initialized")
	}

	if ps.limits == nil {
		t.Error("limits not initialized")
	}
}

// TestNew_Options ensures New() can handle passed options
// and return a valid instance of PopSocket or error.
func TestNew_Options(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgresql://localhost:5432/popsocket_test")
	t.Setenv("SESSION_SECRET_KEY", "test-secret")
	s := miniredis.RunT(t)
	t.Setenv("REDIS_URL", s.Addr())

	valkey, err := NewValkeyClient(valkey.ClientOption{DisableCache: true})
	if err != nil {
		t.Fatalf("Expected new valkey client, got %s", err)
	}

	errMsg := "mock option error"
	optionsWithError := func(ps *PopSocket) error {
		return errors.New(errMsg)
	}

	ps, err := New(valkey, optionsWithError)
	if err == nil {
		t.Fatalf("New() failed: %v", err)
	}

	if err == nil {
		t.Fatalf("Expected error, but got none")
	}

	if err.Error() != errMsg {
		t.Fatalf("Expected error message '%s', but got '%s'", errMsg, err.Error())
	}

	if ps != nil {
		t.Fatalf("Expected PopSocket instance to be nil, but got %v", ps)
	}
}

func TestNewMissingConfiguration(t *testing.T) {
	for _, key := range []string{"DATABASE_URL", "SESSION_SECRET_KEY"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv("DATABASE_URL", "postgresql://localhost:5432/popsocket_test")
			t.Setenv("SESSION_SECRET_KEY", "test-secret")
			t.Setenv(key, "")
			ps, err := New(nil)
			if ps != nil || err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("Expected configuration error for %s, got PopSocket=%v, err=%v", key, ps, err)
			}
		})
	}
}

// TestServeWs ensures that ServeWs is upgrading a client's http connect to a websocket.
func TestServeWs(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgresql://localhost:5432/popsocket_test")
	t.Setenv("SESSION_SECRET_KEY", "test-secret")
	s := miniredis.RunT(t)
	defer s.Close()

	t.Setenv("REDIS_URL", s.Addr())
	secretKey, err := testutil.SetRandomTestSecretKey()
	if err != nil {
		t.Fatalf("Unable to set random test secret key: %s", err)
	}

	expectedSID := "foo"
	cookie, err := testutil.CreateSignedCookie(expectedSID, secretKey)
	if err != nil {
		t.Fatalf("Unable to create signed cookie: %s", err)
	}

	vk, err := NewValkeyClient(valkey.ClientOption{DisableCache: true})
	if err != nil {
		t.Fatalf("Expected new valkey client, got %s", err)
	}

	// Reserve an ephemeral port instead of a fixed one (e.g. :8080) so the
	// test server can't collide with an unrelated server already listening
	// on that port, which would hijack the WebSocket handshake.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Unable to reserve an ephemeral port: %v", err)
	}
	addr := ln.Addr().String()
	ln.Close()

	customMux := http.NewServeMux()
	ps, err := New(vk, WithAddress(addr), WithServeMux(customMux))
	if err != nil {
		t.Fatalf("New PopSocket failed: %v", err)
	}

	wsUrl := "ws://" + addr
	customMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		serveWs(ps, w, r)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	ctx = context.WithValue(ctx, USER_ID_KEY, "9")
	ctx = context.WithValue(ctx, SID_KEY, "sid_key")
	defer cancel()

	go func() {
		if err := ps.Start(ctx); err != nil {
			t.Error("Unable to start PopSocket server.")
		}
	}()

	// Wait for the server to start listening before dialing.
	deadline := time.Now().Add(200 * time.Millisecond)
	for {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("PopSocket server never started listening on %s", addr)
		}
	}

	header := http.Header{}
	header.Add("Cookie", fmt.Sprintf("connect.sid=%s", cookie))

	conn, _, err := websocket.Dial(ctx, wsUrl, &websocket.DialOptions{
		HTTPHeader: header,
	})
	if err != nil {
		t.Fatalf("Failed to connect to WebSocket server: %v", err)
	}

	time.Sleep(100 * time.Millisecond)

	clients := ps.totalClients()
	if clients != 1 {
		t.Errorf("Expected 1 client, got %d", clients)
	}

	psMessage := ipc.EventMessage{Event: ipc.EventType_CONNECT}
	m, err := proto.Marshal(&psMessage)
	if err != nil {
		t.Fatalf("Failed to marshal message: %v", err)
	}

	err = conn.Write(ctx, websocket.MessageBinary, m)
	if err != nil {
		t.Fatalf("Failed to send message to server: %v", err)
	}

	_, msg, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("Failed to read message from server: %v", err)
	}

	var message ipc.EventMessage
	err = proto.Unmarshal(msg, &message)
	if err != nil {
		t.Fatalf("Failed to unmarshal message: %v, got %s", err, string(msg))
	}

	if message.GetEvent() != ipc.EventType_CONNECT {
		t.Errorf("Expected event '%s', got '%s'", ipc.EventType_CONNECT, message.Event)
	}

	conn.Close(websocket.StatusNormalClosure, "Disconnecting from websocket, should be 0 clients connected.")
	time.Sleep(100 * time.Millisecond)

	clients = ps.totalClients()
	if clients != 0 {
		t.Errorf("Expected 0 clients after closing connection, got %d", clients)
	}
}

// TestHeartbeatClosesInvalidSession bans the user of an open connection,
// after the database was briefly unavailable.
func TestHeartbeatClosesInvalidSession(t *testing.T) {
	var checks atomic.Int32
	store := &MockSessionStore{
		IsValidFunc: func(context.Context, string, int32) (bool, error) {
			switch checks.Add(1) {
			case 1:
				return false, errors.New("database unavailable")
			case 2:
				return true, nil
			default:
				return false, nil
			}
		},
	}
	logger, _ := newTestLogger()
	p := &PopSocket{
		logger:            logger,
		unregister:        make(chan *Client, 1),
		SessionMiddleware: NewSessionMiddleware(store),
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		client := newClient(r.Context(), "conn", conn)
		ctx, cancel := context.WithCancelCause(context.Background())
		go p.messageReceiver(ctx, client, cancel)
		go p.heartbeat(ctx, client, time.Millisecond, cancel)
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()

	if _, _, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("Expected the server to close the connection, got %v", err)
	}
	if got := checks.Load(); got != 3 {
		t.Errorf("Expected 3 session checks, got %d", got)
	}
	select {
	case <-p.unregister:
	case <-ctx.Done():
		t.Error("Expected the client to be unregistered")
	}
}

// TestWithOpts ensures that the PopSocket instance sets and uses
// the passed WithXXX values.
func TestWithOpts(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgresql://localhost:5432/popsocket_test")
	t.Setenv("SESSION_SECRET_KEY", "test-secret")
	t.Run("With Address", func(t *testing.T) {
		s := miniredis.RunT(t)
		defer s.Close()

		t.Setenv("REDIS_URL", s.Addr())

		addr := ":8080"
		valkey, err := NewValkeyClient(valkey.ClientOption{DisableCache: true})
		if err != nil {
			t.Fatalf("Expected new valkey client, got %s", err)
		}

		ps, err := New(valkey, WithAddress(addr))
		if err != nil {
			t.Fatalf("New() with WithAddress failed: %v", err)
		}

		if ps.httpServer.Addr != addr {
			t.Errorf("Expected address %s, got %s", addr, ps.httpServer.Addr)
		}
	})

	t.Run("With ServeMux", func(t *testing.T) {
		s := miniredis.RunT(t)
		defer s.Close()

		t.Setenv("REDIS_URL", s.Addr())

		valkey, err := NewValkeyClient(valkey.ClientOption{DisableCache: true})
		if err != nil {
			t.Fatalf("Expected new valkey client, got %s", err)
		}

		customMux := http.NewServeMux()
		ps, err := New(valkey, WithServeMux(customMux))
		if err != nil {
			t.Fatalf("New() with WithServeMux failed: %v", err)
		}
		if ps.httpServer.Handler != customMux {
			t.Error("Custom ServeMux not set correctly")
		}
	})

	t.Run("With MessageService", func(t *testing.T) {
		s := miniredis.RunT(t)
		defer s.Close()

		t.Setenv("REDIS_URL", s.Addr())

		vk, err := NewValkeyClient(valkey.ClientOption{DisableCache: true})
		if err != nil {
			t.Fatalf("Expected new valkey client, got %s", err)
		}
		messageStore := NewMessageStore(vk, mock_db.New(t))
		messageService := NewMessageService(messageStore)

		ps, err := New(vk, WithMessageService(messageService))
		if err != nil {
			t.Fatalf("New() with WithMessageService failed: %v", err)
		}

		if ps.MessageService != messageService {
			t.Errorf("Expected message service %v, got %v", messageService, ps.MessageService)
		}
	})

	t.Run("With SessionMiddleware", func(t *testing.T) {
		s := miniredis.RunT(t)
		defer s.Close()

		t.Setenv("REDIS_URL", s.Addr())

		vk, err := NewValkeyClient(valkey.ClientOption{DisableCache: true})
		if err != nil {
			t.Fatalf("Expected new valkey client, got %s", err)
		}
		sessionStore := NewSessionStore(mock_db.New(t))
		sessionMiddleware := NewSessionMiddleware(sessionStore)

		ps, err := New(vk, WithSessionMiddleware(sessionMiddleware))
		if err != nil {
			t.Fatalf("New() with SessionMiddleware failed: %v", err)
		}

		if ps.SessionMiddleware != sessionMiddleware {
			t.Errorf("Expected session middleware %v, got %v", sessionMiddleware, ps.SessionMiddleware)
		}
	})
}
