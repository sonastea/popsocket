package db

import (
	"os"
	"testing"
	"time"
)

// Without it, an idle connection that silently broke holds up the request.
func TestNewPostgresHasPingTimeout(t *testing.T) {
	database, err := NewPostgres(t.Context(), "postgresql://postgres@localhost:5432/test")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if got := database.(*postgres).pool.Config().PingTimeout; got <= 0 || got > 5*time.Second {
		t.Errorf("PingTimeout = %v, want a few seconds", got)
	}
}

func TestNewPostgresHasTimeouts(t *testing.T) {
	t.Setenv("PGCONNECT_TIMEOUT", "")
	for _, tt := range []struct {
		query, statement, lock string
		connect                time.Duration
	}{
		{"", "15000", "4000", connectTimeout},
		{"?connect_timeout=9&statement_timeout=20000&lock_timeout=0", "20000", "0", 9 * time.Second},
	} {
		database, err := NewPostgres(t.Context(), "postgresql://postgres@localhost:5432/test"+tt.query)
		if err != nil {
			t.Fatal(err)
		}
		config := database.(*postgres).pool.Config().ConnConfig
		database.Close()
		if got := config.ConnectTimeout; got != tt.connect {
			t.Errorf("%q: ConnectTimeout = %v, want %v", tt.query, got, tt.connect)
		}
		for name, want := range map[string]string{"statement_timeout": tt.statement, "lock_timeout": tt.lock} {
			if got := config.RuntimeParams[name]; got != want {
				t.Errorf("%q: %s = %q, want %q", tt.query, name, got, want)
			}
		}
	}
}

func TestPostgresUsesTimeouts(t *testing.T) {
	url := os.Getenv("POPSOCKET_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set POPSOCKET_TEST_DATABASE_URL to run PostgreSQL tests and benchmarks")
	}
	database, err := NewPostgres(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	var statement, lock string
	if err := database.QueryRow(t.Context(), `SELECT current_setting('statement_timeout'), current_setting('lock_timeout')`).Scan(&statement, &lock); err != nil {
		t.Fatal(err)
	}
	if statement != "15s" || lock != "4s" {
		t.Errorf("statement_timeout = %s, lock_timeout = %s, want 15s and 4s", statement, lock)
	}
}
