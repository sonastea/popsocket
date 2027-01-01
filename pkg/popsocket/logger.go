package popsocket

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	ipc "github.com/sonastea/kpoppop-grpc/ipc/go"
	"github.com/sonastea/popsocket/pkg/prettylog"
)

const serviceName = "popsocket"

// Keys of attributes. They're flat, and those without our prefix are from the
// OpenTelemetry semantic conventions.
const (
	serviceNameKey    = "service.name"
	serviceVersionKey = "service.version"
	instanceIDKey     = "service.instance.id"
	serverAddressKey  = "server.address"
	serverPortKey     = "server.port"
	userIDKey         = "user.id"
	errorMessageKey   = "error.message"
	errorTypeKey      = "error.type"
	stacktraceKey     = "exception.stacktrace"

	connIDKey         = "popsocket.conn.id"
	connDurationKey   = "popsocket.conn.duration_ms"
	connectedUsersKey = "popsocket.connected_users"
	closeReasonKey    = "popsocket.close.reason"
	closeCodeKey      = "popsocket.close.code"
	eventTypeKey      = "popsocket.event.type"
	messageSizeKey    = "popsocket.message.size_bytes"
	outageDurationKey = "popsocket.outage.duration_ms"
)

// Values of error.type.
const (
	errMalformed          = "malformed"
	errLooksLikeEvent     = "looks_like_event"
	errUnsupportedEvent   = "unsupported_event"
	errInvalidValue       = "invalid_value"
	errUnknownRecipient   = "unknown_recipient"
	errNotInConversation  = "not_in_conversation"
	errTooManyConnections = "too_many_connections"
	errRateLimited        = "rate_limited"
)

// LogFormat is how lines are written.
type LogFormat string

const (
	// LogFormatJSON is one object per line, for the OpenTelemetry Collector.
	LogFormatJSON LogFormat = "json"
	// LogFormatPretty is for reading them during development.
	LogFormatPretty LogFormat = "pretty"
)

var currentLogger atomic.Pointer[slog.Logger]

// NewLogger returns a logger with the service on every line. Not in the pretty
// format, there is only one service during development.
func NewLogger(w io.Writer, format LogFormat, level slog.Level) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}
	if format == LogFormatPretty {
		return slog.New(prettylog.NewHandler(opts, prettylog.WithDestinationWriter(w)))
	}
	attrs := []slog.Attr{slog.String(serviceNameKey, serviceName)}
	if version := buildVersion(); version != "" {
		attrs = append(attrs, slog.String(serviceVersionKey, version))
	}
	return slog.New(slog.NewJSONHandler(w, opts).WithAttrs(attrs))
}

// buildVersion is empty when it was built without version control.
func buildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "(devel)" {
		return ""
	}
	return info.Main.Version
}

// SetLogger sets what Logger returns. Call it before anything else, a PopSocket
// keeps the one it was created with. Libraries that print with the log package,
// like net/http, use it too.
func SetLogger(l *slog.Logger) {
	currentLogger.Store(l)
	log.SetFlags(0)
	log.SetOutput(libraryWriter{l})
}

// Logger returns the logger that everything shares, which writes JSON to stderr
// unless SetLogger was called.
func Logger() *slog.Logger {
	if l := currentLogger.Load(); l != nil {
		return l
	}
	currentLogger.CompareAndSwap(nil, NewLogger(os.Stderr, LogFormatJSON, slog.LevelInfo))
	return currentLogger.Load()
}

// libraryWriter makes an event of what is printed with the log package.
type libraryWriter struct {
	logger *slog.Logger
}

func (w libraryWriter) Write(b []byte) (int, error) {
	// Panics in a handler have the stack after the first line.
	text, stack, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	attrs := []slog.Attr{ErrorAttr(errors.New(text))}
	if stack != "" {
		attrs = append(attrs, slog.String(stacktraceKey, stack))
	}
	w.logger.LogAttrs(context.Background(), slog.LevelError, "library error", attrs...)
	return len(b), nil
}

type loggerContextKey struct{}

// withLogger adds the logger of a connection to its context, for the stores.
func withLogger(ctx context.Context, l *slog.Logger) context.Context {
	return context.WithValue(ctx, loggerContextKey{}, l)
}

func loggerFrom(ctx context.Context) (*slog.Logger, bool) {
	l, ok := ctx.Value(loggerContextKey{}).(*slog.Logger)
	return l, ok
}

// userLogger is for what is done for a user, with the connection if it's known.
func userLogger(ctx context.Context, userID int32) *slog.Logger {
	if l, ok := loggerFrom(ctx); ok {
		return l
	}
	return Logger().With(userIDAttr(userID))
}

// log never returns nil, PopSockets that aren't made with New don't have a logger.
func (p *PopSocket) log() *slog.Logger {
	if p.logger == nil {
		return Logger()
	}
	return p.logger
}

// clientLogger has the user and the connection on every line.
func (p *PopSocket) clientLogger(client client) *slog.Logger {
	if c, ok := client.(*Client); ok && c.logger != nil {
		return c.logger
	}
	return p.log().With(userIDAttr(client.ID()), slog.String(connIDKey, client.ConnID()))
}

// userIDValue is only formatted when the line is written.
type userIDValue int32

func (id userIDValue) LogValue() slog.Value {
	return slog.StringValue(strconv.FormatInt(int64(id), 10))
}

func userIDAttr(userID int32) slog.Attr {
	return slog.Any(userIDKey, userIDValue(userID))
}

// eventTypeValue is only formatted when the line is written.
type eventTypeValue ipc.EventType

func (e eventTypeValue) LogValue() slog.Value {
	return slog.StringValue(ipc.EventType(e).String())
}

func serverAttrs(addr string) []slog.Attr {
	host, port, err := net.SplitHostPort(addr)
	number, portErr := strconv.Atoi(port)
	if err != nil || portErr != nil {
		return []slog.Attr{slog.String(serverAddressKey, addr)}
	}
	if host == "" {
		return []slog.Attr{slog.Int(serverPortKey, number)}
	}
	return []slog.Attr{slog.String(serverAddressKey, host), slog.Int(serverPortKey, number)}
}

// failureLevel is for failures that can be because the client left, which isn't a
// problem.
func failureLevel(err error, level slog.Level) slog.Level {
	if errors.Is(err, context.Canceled) {
		return slog.LevelDebug
	}
	return level
}

// outage is for what is retried all the time. Only the start and the end of it
// failing are logged. It isn't safe for concurrent use.
type outage struct {
	since time.Time
	// minor is for what everything works without.
	minor bool
}

func (o *outage) failed(ctx context.Context, l *slog.Logger, msg string, err error) {
	if !o.since.IsZero() || errors.Is(err, context.Canceled) {
		return
	}
	o.since = time.Now()
	level := slog.LevelError
	if o.minor {
		level = slog.LevelWarn
	}
	l.LogAttrs(ctx, level, msg, ErrorAttr(err))
}

func (o *outage) recovered(ctx context.Context, l *slog.Logger, msg string) {
	if o.since.IsZero() {
		return
	}
	l.LogAttrs(ctx, slog.LevelInfo, msg, slog.Int64(outageDurationKey, time.Since(o.since).Milliseconds()))
	o.since = time.Time{}
}
