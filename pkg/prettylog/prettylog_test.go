package prettylog

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
)

type newHandlerTestCase struct {
	expectedWriter           any
	handlerOptions           *slog.HandlerOptions
	expectedReplace          func(groups []string, a slog.Attr) slog.Attr
	name                     string
	options                  []Option
	expectedLevel            slog.Level
	expectedColor            bool
	expectedOutputEmptyAttrs bool
}

// TestNew tests the `new` function with multiple scenarios using a slice of structs.
func TestNew(t *testing.T) {
	t.Parallel()

	tests := []newHandlerTestCase{
		{
			name:            "Default Options",
			handlerOptions:  nil,
			expectedWriter:  nil,
			expectedColor:   false,
			expectedLevel:   slog.LevelInfo,
			expectedReplace: nil,
		},
		{
			name:           "With Handler Options",
			handlerOptions: &slog.HandlerOptions{Level: slog.LevelWarn, AddSource: true},
			expectedWriter: nil,
			expectedColor:  false,
			expectedLevel:  slog.LevelWarn,
		},
		{
			name:            "With Custom Writer and With Color",
			handlerOptions:  nil,
			options:         []Option{WithDestinationWriter(os.Stdout), WithColor()},
			expectedWriter:  os.Stdout,
			expectedColor:   true,
			expectedLevel:   slog.LevelInfo,
			expectedReplace: nil,
		},
		{
			name:           "With ReplaceAttr Function",
			handlerOptions: &slog.HandlerOptions{ReplaceAttr: func(groups []string, attr slog.Attr) slog.Attr { return slog.Attr{Key: "REPLACED"} }},
			expectedWriter: nil,
			expectedColor:  false,
			expectedLevel:  slog.LevelInfo,
		},
		{
			name:            "Without Color",
			handlerOptions:  nil,
			options:         []Option{WithoutColor()},
			expectedWriter:  nil,
			expectedColor:   false,
			expectedLevel:   slog.LevelInfo,
			expectedReplace: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := new(tt.handlerOptions, tt.options...)

			if handler == nil {
				t.Fatalf("Expected a handler instance, got nil")
			}

			if tt.expectedWriter != nil && handler.writer != tt.expectedWriter {
				t.Errorf("Expected writer %v, got %v", tt.expectedWriter, handler.writer)
			}

			if handler.colorize != tt.expectedColor {
				t.Errorf("Expected colorize to be %v, got %v", tt.expectedColor, handler.colorize)
			}

			if !handler.handler.Enabled(context.TODO(), tt.expectedLevel) {
				t.Errorf("Expected handler to be enabled for level %v, but it was not", tt.expectedLevel)
			}

			if tt.handlerOptions != nil && tt.handlerOptions.ReplaceAttr != nil {
				attr := handler.r([]string{}, slog.Attr{Key: slog.LevelKey, Value: slog.StringValue("INFO")})
				if attr.Key != "REPLACED" {
					t.Errorf("Expected ReplaceAttr to modify the key to 'REPLACED', got %s", attr.Key)
				}
			}
		})
	}
}

// TestNewHandler tests the `NewHandler` function to ensure it returns the properly defined defaults.
func TestNewHandler(t *testing.T) {
	t.Parallel()

	tests := []newHandlerTestCase{
		{
			name:            "Default Options",
			handlerOptions:  nil,
			options:         nil,
			expectedWriter:  os.Stderr,
			expectedColor:   true,
			expectedLevel:   slog.LevelInfo,
			expectedReplace: nil,
		},
		{
			name:                     "Without Empty Attrs",
			handlerOptions:           nil,
			options:                  []Option{WithOutputEmptyAttrs()},
			expectedWriter:           os.Stderr,
			expectedColor:            true,
			expectedLevel:            slog.LevelInfo,
			expectedReplace:          nil,
			expectedOutputEmptyAttrs: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := NewHandler(&slog.HandlerOptions{
				Level:       slog.LevelInfo,
				AddSource:   false,
				ReplaceAttr: nil,
			})

			if handler.writer != tt.expectedWriter {
				t.Errorf("Expected writer %v, got %v", tt.expectedWriter, handler.writer)
			}

			if handler.colorize != tt.expectedColor {
				t.Errorf("Expected colorize to be %v, got %v", tt.expectedColor, handler.colorize)
			}

			if strings.Contains(tt.name, "Empty Attrs") && handler.outputEmptyAttrs != false {
				t.Errorf("Expected outputEmptyAttrs to be %v, got %v", tt.expectedOutputEmptyAttrs, handler.outputEmptyAttrs)
			}
		})
	}
}

func TestHandleWritesOneLine(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		log     func(l *slog.Logger)
		want    string
		options []Option
	}{
		"without attributes": {func(l *slog.Logger) { l.Info("msg") }, "INFO: msg", nil},
		"in order": {
			func(l *slog.Logger) { l.With("z", 1).Warn("msg", "a.b", "two words", "n", 12345678) },
			`WARN: msg z=1 a.b="two words" n=12345678`, nil,
		},
		"lines": {func(l *slog.Logger) { l.Info("msg", "a", "1\n2") }, `INFO: msg a="1\n2"`, nil},
		"group": {func(l *slog.Logger) { l.WithGroup("g").Info("msg", "a", 1) }, "INFO: msg g.a=1", nil},
		"empty": {func(l *slog.Logger) { l.Info("msg") }, "INFO: msg {}", []Option{WithOutputEmptyAttrs()}},
		"empty after With and WithGroup": {
			func(l *slog.Logger) { l.With(slog.Attr{}).WithGroup("g").Info("msg") },
			"INFO: msg {}",
			[]Option{WithOutputEmptyAttrs()},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			tt.log(slog.New(NewHandler(nil, append(tt.options, WithDestinationWriter(&buf), WithoutColor())...)))
			timestamp := regexp.MustCompile(`^\[\d\d:\d\d:\d\d\.\d{3}\] `)
			if got := buf.String(); !timestamp.MatchString(got) || timestamp.ReplaceAllString(got, "") != tt.want+"\n" {
				t.Errorf("wrote %q, want %q", got, tt.want)
			}
		})
	}
}

// The writer isn't safe for concurrent use, the race detector notices when it's
// used outside of the mutex. Derived handlers share it.
func TestHandleConcurrently(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := slog.New(NewHandler(nil, WithDestinationWriter(&buf), WithoutColor()))
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			for range 50 {
				logger.With("i", i).Info("msg")
			}
		})
	}
	wg.Wait()
	line := regexp.MustCompile(`^\[[\d:.]+\] INFO: msg i=\d+\n$`)
	lines := 0
	for got := range strings.Lines(buf.String()) {
		lines++
		if !line.MatchString(got) {
			t.Fatalf("wrote %q", got)
		}
	}
	if lines != 1000 {
		t.Errorf("wrote %d lines, want 1000", lines)
	}
}
