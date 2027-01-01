package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	mock_db "github.com/sonastea/popsocket/internal/mock/db"
	"github.com/sonastea/popsocket/pkg/popsocket"
	"github.com/sonastea/popsocket/pkg/testutil"
)

// TestRun uses a mock database to exercise the missing-session path.
func TestRun(t *testing.T) {
	database := mock_db.New(t)
	database.PingFunc = func(context.Context) error { return nil }
	database.ExecFunc = func(context.Context, string, ...any) (pgconn.CommandTag, error) {
		return pgconn.CommandTag{}, nil
	}
	var sessionQueried atomic.Bool
	database.SendBatchFunc = noMessages
	database.QueryRowFunc = func(_ context.Context, query string, _ ...any) pgx.Row {
		if !strings.Contains(query, `"Session"`) {
			return anyRow
		}
		sessionQueried.Store(true)
		return mock_db.RowFunc(func(...any) error { return pgx.ErrNoRows })
	}

	ctx, wsURL, cookie := startRun(t, WithDB(database))
	assertUnauthorized(t, ctx, wsURL, cookie)
	if !sessionQueried.Load() {
		t.Fatal("Expected a session lookup before rejecting the request")
	}
}

// noMessages and anyRow are what starting asks for, without a database.
func noMessages(context.Context, *pgx.Batch) pgx.BatchResults { return emptyBatch{} }

var anyRow = mock_db.RowFunc(func(...any) error { return nil })

type emptyBatch struct{ pgx.BatchResults }

func (emptyBatch) Close() error { return nil }

func TestRunMissingConfiguration(t *testing.T) {
	for _, key := range []string{"DATABASE_URL", "SESSION_SECRET_KEY"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv("DATABASE_URL", "postgresql://localhost:5432/popsocket_test")
			t.Setenv("SESSION_SECRET_KEY", "test-secret")
			t.Setenv(key, "")
			err := Run(t.Context(), nil)
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("Expected configuration error for %s, got %v", key, err)
			}
		})
	}
}

func TestLoadLimitInbox(t *testing.T) {
	for value, want := range map[string]bool{"": true, "false": false, "true": true, "1": true} {
		t.Setenv("LIMIT_INBOX", value)
		if got, err := loadLimitInbox(); got != want || err != nil {
			t.Errorf("%q: %t, %v; want %t", value, got, err, want)
		}
	}
	t.Setenv("LIMIT_INBOX", "50")
	t.Setenv("DATABASE_URL", "postgresql://localhost:5432/popsocket_test")
	t.Setenv("SESSION_SECRET_KEY", "test-secret")
	if err := Run(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "LIMIT_INBOX") {
		t.Errorf("Run = %v, want an error about LIMIT_INBOX", err)
	}
}

func TestLoadLogger(t *testing.T) {
	for _, tt := range []struct {
		format, level string
		want          slog.Level
		pretty        bool
	}{
		{"", "", slog.LevelInfo, false},
		{"json", "debug", slog.LevelDebug, false},
		{"pretty", "info", slog.LevelInfo, true},
		{"", "warn", slog.LevelWarn, false},
		{"pretty", "error", slog.LevelError, true},
	} {
		t.Setenv("LOG_FORMAT", tt.format)
		t.Setenv("LOG_LEVEL", tt.level)
		var buf bytes.Buffer
		logger, err := loadLogger(&buf)
		if err != nil {
			t.Errorf("%q, %q: %v", tt.format, tt.level, err)
			continue
		}
		if !logger.Enabled(t.Context(), tt.want) || logger.Enabled(t.Context(), tt.want-1) {
			t.Errorf("%q, %q: level isn't %v", tt.format, tt.level, tt.want)
		}
		logger.Error("test")
		if got := !json.Valid(buf.Bytes()); got != tt.pretty {
			t.Errorf("%q: logged %q", tt.format, &buf)
		}
	}

	for _, tt := range []struct{ key, value string }{
		{"LOG_FORMAT", "text"}, {"LOG_FORMAT", "JSON"}, {"LOG_LEVEL", "verbose"}, {"LOG_LEVEL", "info+1"},
	} {
		t.Run(tt.key+"="+tt.value, func(t *testing.T) {
			t.Setenv("LOG_FORMAT", "")
			t.Setenv("LOG_LEVEL", "")
			t.Setenv(tt.key, tt.value)
			if _, err := loadLogger(io.Discard); err == nil || !strings.Contains(err.Error(), tt.key) {
				t.Errorf("loadLogger = %v, want an error about %s", err, tt.key)
			}
		})
	}
}

// Anything that stops it from starting is a single event too.
func TestStartupFailureIsLogged(t *testing.T) {
	if os.Getenv("POPSOCKET_TEST_MAIN") != "" {
		main()
		return
	}
	for name, tt := range map[string]struct {
		env  string
		want string
	}{
		"format": {"LOG_FORMAT=xml", "LOG_FORMAT"},
		"level":  {"LOG_LEVEL=all", "LOG_LEVEL"},
		"valkey": {"REDIS_URL=redis://:PRIVATE@127.0.0.1:1", "failed to create valkey client"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestStartupFailureIsLogged$")
			cmd.Env = append(os.Environ(), "POPSOCKET_TEST_MAIN=1", "LOG_FORMAT=", "LOG_LEVEL=", tt.env)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			var exit *exec.ExitError
			if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("exited with %v, want status 1", err)
			}
			var event map[string]any
			if err := json.Unmarshal(stderr.Bytes(), &event); err != nil {
				t.Fatalf("logged %q, want one JSON object: %v", &stderr, err)
			}
			text, _ := event["error.message"].(string)
			if event["msg"] != "server failed" || event["level"] != "ERROR" || event["service.name"] != "popsocket" || !strings.Contains(text, tt.want) {
				t.Errorf("logged %s", &stderr)
			}
			if strings.Contains(stderr.String(), "PRIVATE") {
				t.Errorf("logged a secret: %s", &stderr)
			}
		})
	}
}

func TestRunInvalidDatabaseURL(t *testing.T) {
	t.Setenv("DATABASE_URL", "invalid-conn-string")
	t.Setenv("SESSION_SECRET_KEY", "test-secret")
	err := Run(t.Context(), nil)
	if err == nil || !strings.Contains(err.Error(), "failed to create database instance") {
		t.Fatalf("Expected invalid database URL error, got %v", err)
	}
}

func TestRunDatabaseErrors(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgresql://localhost:5432/popsocket_test")
	t.Setenv("SESSION_SECRET_KEY", "test-secret")
	connectionErr := errors.New("database unavailable")
	schemaErr := &pgconn.PgError{Code: "42P01", Message: `relation "Session" does not exist`}
	for _, tt := range []struct {
		ping        func(context.Context) error
		exec        func(context.Context, string, ...any) (pgconn.CommandTag, error)
		wantErr     error
		name        string
		wantMessage string
	}{
		{
			name:        "connection error",
			ping:        func(context.Context) error { return connectionErr },
			wantErr:     connectionErr,
			wantMessage: "failed to connect to database",
		},
		{
			name: "missing schema",
			ping: func(context.Context) error { return nil },
			exec: func(context.Context, string, ...any) (pgconn.CommandTag, error) {
				return pgconn.CommandTag{}, schemaErr
			},
			wantErr:     schemaErr,
			wantMessage: "database migrated by kpoppop",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			database := mock_db.New(t)
			database.PingFunc = tt.ping
			database.ExecFunc = tt.exec
			err := Run(t.Context(), nil, WithDB(database))
			if !errors.Is(err, tt.wantErr) || !strings.Contains(err.Error(), tt.wantMessage) {
				t.Fatalf("Expected %s wrapping %v, got %v", tt.wantMessage, tt.wantErr, err)
			}
		})
	}
}

// A migration can have a table locked for as long as it takes.
func TestRunDoesNotWaitForeverForTheDatabase(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgresql://localhost:5432/popsocket_test")
	t.Setenv("SESSION_SECRET_KEY", "test-secret")
	wait := func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Hour):
			return errors.New("waited for an hour")
		}
	}
	for name, ping := range map[string]func(context.Context) error{
		"connection": wait,
		"schema":     func(context.Context) error { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				database := mock_db.New(t)
				database.PingFunc = ping
				database.ExecFunc = func(ctx context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
					return pgconn.CommandTag{}, wait(ctx)
				}
				if err := Run(t.Context(), nil, WithDB(database)); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("Run = %v, want a timeout", err)
				}
			})
		})
	}
}

func startRun(t *testing.T, opts ...runOption) (context.Context, string, string) {
	t.Helper()
	s := miniredis.RunT(t)
	t.Setenv("REDIS_URL", s.Addr())
	t.Setenv("DATABASE_URL", "postgresql://localhost:5432/popsocket_test")
	t.Setenv("SESSION_SECRET_KEY", "test-secret")

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	t.Setenv("POPSOCKET_ADDR", addr)

	cookie, err := testutil.CreateSignedCookie("foo", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	client, err := popsocket.NewValkeyClient()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	errCh := make(chan error, 1)
	go func() {
		defer close(errCh)
		errCh <- Run(ctx, client, opts...)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errCh:
			if err != nil && err != http.ErrServerClosed {
				t.Errorf("Server encountered an error: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("Timed out waiting for server shutdown")
		}
	})

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			conn.Close()
			return ctx, "ws://" + addr + "/", cookie
		}
		select {
		case err := <-errCh:
			t.Fatalf("Server stopped before becoming ready: %v", err)
		case <-ctx.Done():
			t.Fatalf("Server did not start: %v", ctx.Err())
		case <-ticker.C:
		}
	}
}

func assertUnauthorized(t *testing.T, ctx context.Context, wsURL, cookie string) {
	t.Helper()
	header := http.Header{}
	header.Add("Cookie", fmt.Sprintf("connect.sid=%s", cookie))
	conn, response, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: header})
	if err == nil {
		conn.CloseNow()
		t.Fatal("Expected unauthorized response, got a websocket connection")
	}
	if response == nil {
		t.Fatalf("Expected an HTTP response, got connection error: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("Expected HTTP 401, got %d", response.StatusCode)
	}

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(body)) != popsocket.SESSION_UNAUTHORIZED {
		t.Fatalf("Expected body %q, got %q", popsocket.SESSION_UNAUTHORIZED, body)
	}
}
