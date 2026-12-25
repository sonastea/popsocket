package popsocket

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/sonastea/popsocket/pkg/config"
	"github.com/valkey-io/valkey-go"
)

const (
	// Maximum message size allowed from client.
	MaxMessageSize = int64(1024)

	// writeTimeout sets the maximum duration before timing out writes of the response.
	writeTimeout = 15 * time.Second

	// readTimeout sets the maximum duration for reading the entire request.
	readTimeout = 15 * time.Second

	// idleTimeout sets the maximum amount of time to wait for the next request.
	idleTimeout = 60 * time.Second

	// queryTimeout is how long a request to the database can take.
	queryTimeout = 10 * time.Second

	// saveTimeout is shorter than kpoppop waits for a message to be saved.
	saveTimeout = 5 * time.Second
)

var (
	AllowedOrigins []string

	_ PopSocketInterface = (*PopSocket)(nil)
)

type option func(ps *PopSocket) error

type PopSocketInterface interface {
	LogDebug(string, ...any)
	LogError(string, ...any)
	LogInfo(string, ...any)
	LogWarn(string, ...any)

	manageConnections(ctx context.Context)
	SetupRoutes(mux *http.ServeMux) error
	Start(ctx context.Context) error
}

type PopSocket struct {
	Valkey valkey.Client
	MessageService
	SessionMiddleware
	httpServer  *http.Server
	logger      *slog.Logger
	broadcast   chan []byte
	clients     map[int32]map[string]client
	register    chan *Client
	unregister  chan *Client
	clientCount atomic.Int64
	mu          sync.RWMutex
}

// init loads the default allowed origins for websocket connections.
func init() {
	loadAllowedOrigins()
}

// loadAllowedOrigins gets and sets the the allowed origins from the ALLOWED_ORIGINS env variable.
func loadAllowedOrigins() {
	allowedOrigins := os.Getenv("ALLOWED_ORIGINS")
	if allowedOrigins != "" {
		AllowedOrigins = strings.Split(allowedOrigins, ",")
		for i := range AllowedOrigins {
			AllowedOrigins[i] = strings.TrimSpace(AllowedOrigins[i])
		}
	} else {
		AllowedOrigins = []string{"localhost:3000"}
	}
}

// New initializes a new PopSocket with optional configurations.
func New(valkey valkey.Client, opts ...option) (*PopSocket, error) {
	if err := config.LoadEnvVars(); err != nil {
		return nil, fmt.Errorf("failed to load PopSocket configuration: %w", err)
	}

	ps := &PopSocket{
		broadcast:  make(chan []byte, MaxMessageSize),
		clients:    make(map[int32]map[string]client),
		register:   make(chan *Client),
		unregister: make(chan *Client),

		httpServer: &http.Server{
			Addr:         ":80",
			ReadTimeout:  readTimeout,
			WriteTimeout: writeTimeout,
			IdleTimeout:  idleTimeout,
			Handler:      http.NewServeMux(),
		},
		logger: newLogger(),
		Valkey: valkey,
	}

	// Apply any options passed to configure the PopSocket.
	for _, opt := range opts {
		if err := opt(ps); err != nil {
			return nil, err
		}
	}

	return ps, nil
}

// WithServeMux allows setting a custom ServeMux if it's not nil.
func WithServeMux(mux *http.ServeMux) option {
	return func(ps *PopSocket) error {
		if mux != nil {
			ps.httpServer.Handler = mux
		}
		return nil
	}
}

// WithAddress allows setting a custom port for the PopSocket server.
func WithAddress(addr string) option {
	return func(ps *PopSocket) error {
		if addr != "" {
			ps.httpServer.Addr = addr
		}
		return nil
	}
}

// WithWriteTimeout allows setting a custom write timeout for the HTTP server.
func WithWriteTimeout(timeout time.Duration) option {
	return func(ps *PopSocket) error {
		ps.httpServer.WriteTimeout = timeout
		return nil
	}
}

// WithReadTimeout allows setting a custom read timeout for the HTTP server.
func WithReadTimeout(timeout time.Duration) option {
	return func(ps *PopSocket) error {
		ps.httpServer.ReadTimeout = timeout
		return nil
	}
}

// WithIdleTimeout allows setting a custom idle timeout for the HTTP server.
func WithIdleTimeout(timeout time.Duration) option {
	return func(ps *PopSocket) error {
		ps.httpServer.IdleTimeout = timeout
		return nil
	}
}

// WithMessageService allows passing a custom message store to PopSocket to utilize.
func WithMessageService(service MessageService) option {
	return func(ps *PopSocket) error {
		ps.MessageService = service
		return nil
	}
}

// WithSessionMiddleware allows passing a custom session middleware to PopSocket to utilize.
func WithSessionMiddleware(middleware SessionMiddleware) option {
	return func(ps *PopSocket) error {
		ps.SessionMiddleware = middleware
		return nil
	}
}

// Start launches the PopSocket HTTP server and manages graceful shutdown.
func (p *PopSocket) Start(ctx context.Context) error {
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGINT, syscall.SIGKILL)
	defer cancel()

	go p.manageConnections(ctx)

	serverErrors := make(chan error, 1)

	go func() {
		p.logger.Info(fmt.Sprintf("Starting PopSocket server on %v", p.httpServer.Addr))
		if err := p.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErrors <- err
		}
	}()

	select {
	case <-ctx.Done():
		p.logger.Info("Shutting down PopSocket server...")
		shutdownCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return p.httpServer.Shutdown(shutdownCtx)
	case err := <-serverErrors:
		cancel()
		return err
	}
}

// LogDebug logs a debug message to the underlying slog logger.
func (p *PopSocket) LogDebug(msg string, args ...any) {
	p.logger.Debug(msg, args...)
}

// LogError logs an error message to the underlying slog logger.
func (p *PopSocket) LogError(msg string, args ...any) {
	p.logger.Error(msg, args...)
}

// LogInfo logs an info message to the underlying slog logger.
func (p *PopSocket) LogInfo(msg string, args ...any) {
	p.logger.Info(msg, args...)
}

// LogWarn logs a warning message to the underlying slog logger.
func (p *PopSocket) LogWarn(msg string, args ...any) {
	p.logger.Warn(msg, args...)
}

// totalClients returns the number of connected users, however many connections each has.
// It reads an atomic counter maintained on register/unregister so the hot
// connection paths don't contend on mu just to log a count.
func (p *PopSocket) totalClients() int {
	return int(p.clientCount.Load())
}

// manageConnections listens for client register/unregister events,
// message processing, and handles lifecycle events.
func (p *PopSocket) manageConnections(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return

		case <-p.broadcast:

		case c := <-p.register:
			p.mu.Lock()
			if p.clients[c.ID()] == nil {
				p.clients[c.ID()] = make(map[string]client)
				p.clientCount.Add(1)
			}
			p.clients[c.ID()][c.ConnID()] = c
			p.mu.Unlock()
			p.LogInfo("Joined connection pool", "size", p.totalClients())

		case c := <-p.unregister:
			p.mu.Lock()
			if conns, ok := p.clients[c.ID()]; ok {
				if _, ok := conns[c.ConnID()]; ok {
					close(c.send)
					delete(conns, c.ConnID())
					if len(conns) == 0 {
						delete(p.clients, c.ID())
						p.clientCount.Add(-1)
					}
					p.mu.Unlock()
					p.LogInfo("Left connection pool", "size", p.totalClients())
					continue
				}
			}
			p.mu.Unlock()

		}
	}
}

// serveWs handles incoming websocket connection requests.
func serveWs(p *PopSocket, w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: AllowedOrigins,
	})
	if err != nil {
		p.LogError("[ServeWs] ", "error", err.Error())
		return
	}

	// Not the Sec-WebSocket-Key, clients can use the same one more than once.
	client := newClient(r.Context(), uuid.NewString(), conn)
	client.Conn().SetReadLimit(MaxMessageSize)

	ctx, cancel := context.WithCancelCause(context.Background())

	p.register <- client

	go p.messageReceiver(ctx, client, cancel)
	go p.messageSender(ctx, client)
	go p.heartbeat(ctx, client, 3*time.Second, cancel)
}

// SetupRoutes registers the http routes for the PopSocket server.
func (p *PopSocket) SetupRoutes(mux *http.ServeMux) error {
	mux.HandleFunc("/", p.ValidateCookie(func(w http.ResponseWriter, r *http.Request) {
		serveWs(p, w, r)
	}))

	return nil
}

// heartbeat sends periodic ping messages to the client to ensure the connection is still active.
func (p *PopSocket) heartbeat(ctx context.Context, client *Client, period time.Duration, cancel context.CancelCauseFunc) {
	ticker := time.NewTimer(period)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Manually ping the client.
			if err := client.conn.Ping(ctx); err != nil {
				p.LogInfo(fmt.Sprintf("[%s] ping error: %+v \n", time.Now().Local(), err))
				_ = client.conn.Close(websocket.StatusPolicyViolation, "Pong not received.")
				return
			}

			valid, err := p.sessionStore.IsValid(ctx, client.SID, client.ID())
			if err != nil {
				// Try again on the next heartbeat, stopping here would leave
				// the connection open without ever checking it again.
				p.LogError("Error checking session", "error", err)
				ticker.Reset(period)
				continue
			}
			if !valid {
				p.LogInfo("Session expired or user banned", "clientID", client.ID(), "connID", client.ConnID())
				cancel(errors.New("session expired"))
				return
			}

			// Structured args instead of fmt.Sprintf so nothing is formatted
			// when the debug level is disabled.
			p.LogDebug("Sent heartbeat", "userID", client.ID(), "connID", client.ConnID())
			ticker.Reset(period)
		}
	}
}
