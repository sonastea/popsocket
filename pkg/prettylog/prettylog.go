package prettylog

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
)

const (
	timeFormat = "[15:04:05.000]"

	reset = "\033[0m"

	black        = 30
	red          = 31
	green        = 32
	yellow       = 33
	blue         = 34
	magenta      = 35
	cyan         = 36
	lightGray    = 37
	darkGray     = 90
	lightRed     = 91
	lightGreen   = 92
	lightYellow  = 93
	lightBlue    = 94
	lightMagenta = 95
	lightCyan    = 96
	white        = 97
)

type Handler struct {
	handler          slog.Handler
	r                func([]string, slog.Attr) slog.Attr
	buf              *bytes.Buffer
	mutex            *sync.Mutex
	writer           io.Writer
	colorize         bool
	outputEmptyAttrs bool
}

type Option func(h *Handler)

// colorizer returns a formatted string with a given color code.
func colorizer(colorCode int, v string) string {
	return fmt.Sprintf("\033[%sm%s%s", strconv.Itoa(colorCode), v, reset)
}

// suppressDefaults creates a wrapper function to suppress default
// attributes (e.g., time, level, message) from the log output.
func suppressDefaults(
	next func([]string, slog.Attr) slog.Attr,
) func([]string, slog.Attr) slog.Attr {
	return func(groups []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey ||
			a.Key == slog.LevelKey ||
			a.Key == slog.MessageKey {
			return slog.Attr{}
		}
		if next == nil {
			return a
		}
		return next(groups, a)
	}
}

// new creates and returns a new instance of Handler based
// on the provided handlerOptions and options.
//
//	 Note: `new` does not initialize the `writer` and `colorize` field, and an error will occur
//		if the writer is not set using an option such as [WithDestinationWriter] and [WithColor]
//		or by using the exposed [NewHandler] instead.
func new(handlerOptions *slog.HandlerOptions, options ...Option) *Handler {
	if handlerOptions == nil {
		handlerOptions = &slog.HandlerOptions{}
	}

	buf := &bytes.Buffer{}
	handler := &Handler{
		buf: buf,
		handler: slog.NewTextHandler(buf, &slog.HandlerOptions{
			Level:       handlerOptions.Level,
			AddSource:   handlerOptions.AddSource,
			ReplaceAttr: suppressDefaults(handlerOptions.ReplaceAttr),
		}),
		r:     handlerOptions.ReplaceAttr,
		mutex: &sync.Mutex{},
	}

	for _, opt := range options {
		opt(handler)
	}

	return handler
}

// Enabled returns whether logging is enabled for a given logging level.
func (h *Handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.handler.Enabled(ctx, level)
}

// WithAttrs returns a new Handler with additional attributes.
func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return h.with(h.handler.WithAttrs(attrs))
}

// WithGroup returns a new Handler within a new group.
func (h *Handler) WithGroup(name string) slog.Handler {
	return h.with(h.handler.WithGroup(name))
}

// with returns a copy with another nested handler. It shares the buffer, and the
// mutex for it.
func (h *Handler) with(handler slog.Handler) *Handler {
	c := *h
	c.handler = handler
	return &c
}

// Handle processes a slog.Record and writes formatted output to the configured writer.
func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	colorize := func(code int, value string) string {
		return value
	}
	if h.colorize {
		colorize = colorizer
	}

	var level string
	levelAttr := slog.Attr{
		Key:   slog.LevelKey,
		Value: slog.AnyValue(r.Level),
	}
	if h.r != nil {
		levelAttr = h.r([]string{}, levelAttr)
	}

	if !levelAttr.Equal(slog.Attr{}) {
		level = levelAttr.Value.String() + ":"

		switch r.Level {
		case slog.LevelDebug:
			level = colorize(lightGray, level)
		case slog.LevelInfo:
			level = colorize(cyan, level)
		case slog.LevelWarn:
			level = colorize(lightYellow, level)
		case slog.LevelError:
			level = colorize(red, level)
		default:
			level = colorize(lightMagenta, level)
		}
	}

	var timestamp string
	timeAttr := slog.Attr{
		Key:   slog.TimeKey,
		Value: slog.StringValue(r.Time.Format(timeFormat)),
	}
	if h.r != nil {
		timeAttr = h.r([]string{}, timeAttr)
	}
	if !timeAttr.Equal(slog.Attr{}) {
		timestamp = colorize(lightGray, timeAttr.Value.String())
	}

	var msg string
	msgAttr := slog.Attr{
		Key:   slog.MessageKey,
		Value: slog.StringValue(r.Message),
	}
	if h.r != nil {
		msgAttr = h.r([]string{}, msgAttr)
	}
	if !msgAttr.Equal(slog.Attr{}) {
		msg = colorize(white, msgAttr.Value.String())
	}

	// Also for writing, or lines could be mixed up.
	h.mutex.Lock()
	defer h.mutex.Unlock()
	h.buf.Reset()
	// The nested handler writes the attributes as key=value.
	if err := h.handler.Handle(ctx, r); err != nil {
		return fmt.Errorf("error when calling inner handler's Handle: %w", err)
	}
	attrs := strings.TrimSuffix(h.buf.String(), "\n")
	if attrs == "" && h.outputEmptyAttrs {
		attrs = "{}"
	}
	if attrs != "" {
		attrs = colorize(darkGray, attrs)
	}

	parts := make([]string, 0, 4)
	for _, part := range []string{timestamp, level, msg, attrs} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	_, err := io.WriteString(h.writer, strings.Join(parts, " ")+"\n")
	return err
}

// NewHandler creates a new Handler instance with predefined options.
func NewHandler(opts *slog.HandlerOptions, options ...Option) *Handler {
	options = append([]Option{
		WithDestinationWriter(os.Stderr),
		WithColor(),
	}, options...)

	return new(opts, options...)
}

// WithDestinationWriter sets the destination writer for the handler.
func WithDestinationWriter(writer io.Writer) Option {
	return func(h *Handler) {
		h.writer = writer
	}
}

// WithColor enables colorized output for the handler.
func WithColor() Option {
	return func(h *Handler) {
		h.colorize = true
	}
}

// WithoutColor disables colorized output for the handler.
func WithoutColor() Option {
	return func(h *Handler) {
		h.colorize = false
	}
}

// WithOutputEmptyAttrs enables the output of empty attributes in the log.
func WithOutputEmptyAttrs() Option {
	return func(h *Handler) {
		h.outputEmptyAttrs = true
	}
}
