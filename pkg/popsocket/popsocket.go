package popsocket

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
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
	// Maximum message size allowed from client. Sending more closes the connection.
	// kpoppop allows 5,000 characters, which can be 3 bytes each.
	MaxMessageSize = int64(16 << 10)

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

	// typingTimeout is short, messages of the same client wait for it.
	typingTimeout = time.Second

	// shutdownTimeout is enough for a message that is being saved, and shorter
	// than the 10s docker waits by default.
	shutdownTimeout = 7 * time.Second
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
	// sweepOutage is only used by sweepOnce.
	sweepOutage outage
	httpServer  *http.Server
	logger      *slog.Logger
	broadcast   chan []byte
	clients     map[int32]map[string]client
	limits      *limits
	// instances is nil when this is the only one.
	instances  *instances
	register   chan *Client
	unregister chan *Client
	// done is closed when nothing manages the connections anymore.
	done       <-chan struct{}
	uncleared  unclearedConvos
	deliveries [256]atomic.Uint64
	// saving counts messages that can be in the inbox, but weren't delivered yet.
	saving      [256]atomic.Int64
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
		broadcast:  make(chan []byte),
		clients:    make(map[int32]map[string]client),
		limits:     newLimits(),
		register:   make(chan *Client),
		unregister: make(chan *Client),

		httpServer: &http.Server{
			Addr:         ":80",
			ReadTimeout:  readTimeout,
			WriteTimeout: writeTimeout,
			IdleTimeout:  idleTimeout,
			Handler:      http.NewServeMux(),
		},
		logger: Logger(),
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
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Connections are still managed while shutting down.
	connCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	p.done = connCtx.Done()

	if p.instances != nil {
		// Before anyone can connect, it has to know which messages they already get.
		if err := p.joinInstances(ctx, connCtx); err != nil {
			return err
		}
		defer func() {
			cancel()
			p.instances.running.Wait()
		}()
	}

	go p.manageConnections(connCtx)
	if store, ok := p.sessionStore.(sessionSweeper); ok {
		go p.sweepSessions(connCtx, store, sessionCheckPeriod)
	}

	serverErrors := make(chan error, 1)

	go func() {
		p.log().LogAttrs(ctx, slog.LevelInfo, "server starting", serverAttrs(p.httpServer.Addr)...)
		if err := p.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErrors <- err
		}
	}()

	select {
	case <-ctx.Done():
		// A second signal stops it right away.
		stop()
		p.log().InfoContext(ctx, "server stopping")
		shutdownCtx, cancel := context.WithTimeout(connCtx, shutdownTimeout)
		defer cancel()
		shutdown := make(chan error, 1)
		go func() { shutdown <- p.httpServer.Shutdown(shutdownCtx) }()
		// At the same time, an unfinished request can take until the timeout.
		p.closeClients(shutdownCtx)
		err := <-shutdown
		// Those who were still connecting.
		p.closeClients(shutdownCtx)
		return err
	case err := <-serverErrors:
		return err
	}
}

// closeClients disconnects everyone, and waits for the messages that are being
// saved. Others that they sent but weren't read yet are lost, kpoppop shows that
// those failed. http.Server.Shutdown doesn't know about websockets.
func (p *PopSocket) closeClients(ctx context.Context) {
	closing := make(map[client]struct{})
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		p.mu.RLock()
		remaining := len(p.clients)
		for _, conns := range p.clients {
			for _, c := range conns {
				if _, ok := closing[c]; ok || c.Conn() == nil {
					continue
				}
				closing[c] = struct{}{}
				p.noteClosing(ctx, c, closeServerShutdown, nil)
				// kpoppop reconnects after any status except a normal closure.
				go func() { _ = c.Conn().Close(websocket.StatusGoingAway, "Server is restarting.") }()
			}
		}
		p.mu.RUnlock()
		if remaining == 0 {
			return
		}
		select {
		case <-ctx.Done():
			p.log().LogAttrs(ctx, slog.LevelWarn, "shutdown timed out", slog.Int(connectedUsersKey, remaining))
			return
		case <-ticker.C:
		}
	}
}

// LogDebug logs a debug message to the underlying slog logger.
func (p *PopSocket) LogDebug(msg string, args ...any) {
	p.log().Debug(msg, args...)
}

// LogError logs an error message to the underlying slog logger.
func (p *PopSocket) LogError(msg string, args ...any) {
	p.log().Error(msg, args...)
}

// LogInfo logs an info message to the underlying slog logger.
func (p *PopSocket) LogInfo(msg string, args ...any) {
	p.log().Info(msg, args...)
}

// LogWarn logs a warning message to the underlying slog logger.
func (p *PopSocket) LogWarn(msg string, args ...any) {
	p.log().Warn(msg, args...)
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
			p.clientLogger(c).LogAttrs(ctx, slog.LevelInfo, "connection opened", slog.Int(connectedUsersKey, p.totalClients()))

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
					p.logClosed(ctx, c)
					continue
				}
			}
			p.mu.Unlock()

		}
	}
}

// serveWs handles incoming websocket connection requests.
func serveWs(p *PopSocket, w http.ResponseWriter, r *http.Request) {
	userID, _ := r.Context().Value(USER_ID_KEY).(int32)
	release, ok := p.limits.connect(userID)
	if !ok {
		p.log().LogAttrs(r.Context(), slog.LevelWarn, "connection rejected",
			userIDAttr(userID), slog.String(errorTypeKey, errTooManyConnections))
		tooManyRequests(w)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: AllowedOrigins,
	})
	if err != nil {
		release()
		p.log().LogAttrs(r.Context(), slog.LevelWarn, "handshake rejected", userIDAttr(userID), ErrorAttr(err))
		return
	}

	// Not the Sec-WebSocket-Key, clients can use the same one more than once.
	client := newClient(r.Context(), uuid.NewString(), conn)
	client.Conn().SetReadLimit(MaxMessageSize)
	client.logger = p.clientLogger(client)

	ctx, cancel := context.WithCancelCause(withLogger(context.Background(), client.logger))
	client.cancel = cancel
	client.release = release

	select {
	case p.register <- client:
	case <-p.done:
		release()
		cancel(nil)
		_ = conn.CloseNow()
		return
	}

	period := sessionCheckPeriod
	if _, ok := p.sessionStore.(sessionSweeper); ok {
		period = pingPeriod
	}

	go p.messageReceiver(ctx, client, cancel)
	go p.messageSender(ctx, client)
	go p.heartbeat(ctx, client, period, cancel)
}

// SetupRoutes registers the http routes for the PopSocket server.
func (p *PopSocket) SetupRoutes(mux *http.ServeMux) error {
	mux.HandleFunc("/", p.ValidateCookie(func(w http.ResponseWriter, r *http.Request) {
		serveWs(p, w, r)
	}))

	return nil
}

// heartbeat sends periodic ping messages to the client to ensure the connection is still active.
// It also checks the session, unless sweepSessions does so for all of them.
func (p *PopSocket) heartbeat(ctx context.Context, client *Client, period time.Duration, cancel context.CancelCauseFunc) {
	_, swept := p.sessionStore.(sessionSweeper)
	timer := time.NewTimer(period)
	defer timer.Stop()
	var checks outage

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			// Before the ping, so that not responding to it doesn't avoid the check.
			if !swept && !p.checkSession(ctx, client, &checks) {
				p.noteClosing(ctx, client, closeSessionInvalid, nil)
				cancel(errSessionExpired)
				return
			}

			pingCtx, stop := context.WithTimeout(ctx, pingTimeout)
			err := client.conn.Ping(pingCtx)
			stop()
			// Pongs wait for the messages before them, so somebody can be busy
			// instead of gone.
			if err != nil && ctx.Err() == nil && client.isActive() {
				timer.Reset(period)
				continue
			}
			if err != nil {
				if ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
					p.noteClosing(ctx, client, closePingFailed, err)
				}
				// Without a handshake, there is likely nobody to respond to it.
				_ = client.conn.CloseNow()
				return
			}

			p.clientLogger(client).DebugContext(ctx, "heartbeat answered")
			timer.Reset(period)
		}
	}
}

// checkSession reports whether the client can stay connected.
func (p *PopSocket) checkSession(ctx context.Context, client *Client, checks *outage) bool {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	valid, err := p.sessionStore.IsValid(ctx, client.SID, client.ID())
	if err != nil {
		// Try again on the next heartbeat.
		checks.failed(ctx, p.clientLogger(client), "session check failed", err)
		return true
	}
	checks.recovered(ctx, p.clientLogger(client), "session check recovered")
	return valid
}
