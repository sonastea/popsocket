package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	mock_db "github.com/sonastea/popsocket/internal/mock/db"
	"github.com/sonastea/popsocket/pkg/db"
	"github.com/sonastea/popsocket/pkg/popsocket"
)

func getHealth(h http.Handler) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	return w
}

// With the real clock, waiting for a mutex holds up the one of synctest.
func TestHealthIsShared(t *testing.T) {
	var pings atomic.Int32
	h := &health{ping: func(context.Context) error {
		pings.Add(1)
		time.Sleep(20 * time.Millisecond)
		return nil
	}}
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if got := getHealth(h).Code; got != http.StatusOK {
				t.Errorf("status %d, want 200", got)
			}
		})
	}
	wg.Wait()
	if got := pings.Load(); got != 1 {
		t.Errorf("%d pings for 50 requests, want 1", got)
	}
}

func TestHealthFollowsTheDatabase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var err error
		h := &health{ping: func(context.Context) error { return err }}
		if got := getHealth(h).Code; got != http.StatusOK {
			t.Errorf("status %d, want 200", got)
		}
		err = errors.New("PRIVATE")
		time.Sleep(healthPeriod)
		if w := getHealth(h); w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "PRIVATE") {
			t.Errorf("responded %d %q, want 503 without the reason", w.Code, w.Body)
		}
		err = nil
		time.Sleep(healthPeriod)
		if got := getHealth(h).Code; got != http.StatusOK {
			t.Errorf("status %d after it recovered, want 200", got)
		}
	})
}

func TestHealthDoesNotWaitForever(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &health{ping: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }}
		start := time.Now()
		if got := getHealth(h).Code; got != http.StatusServiceUnavailable || time.Since(start) != healthTimeout {
			t.Errorf("status %d after %v, want 503 after %v", got, time.Since(start), healthTimeout)
		}
	})
}

// It doesn't need a session, everything else does.
func TestRunServesHealth(t *testing.T) {
	database := mock_db.New(t)
	database.PingFunc = func(context.Context) error { return nil }
	database.ExecFunc = func(context.Context, string, ...any) (pgconn.CommandTag, error) { return pgconn.CommandTag{}, nil }
	database.SendBatchFunc = noMessages
	database.QueryRowFunc = func(context.Context, string, ...any) pgx.Row { return anyRow }
	_, wsURL, _ := startRun(t, WithDB(database))
	// A spare connection that isn't used would hold up the shutdown.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	for path, want := range map[string]int{"healthz": http.StatusOK, "": http.StatusUnauthorized} {
		response, err := client.Get("http" + strings.TrimPrefix(wsURL, "ws") + path)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != want {
			t.Errorf("/%s: status %d, want %d", path, response.StatusCode, want)
		}
	}
}

// fakePool has stats that a test changes, and what is logged about them.
type fakePool struct {
	logged bytes.Buffer
	stats  db.PoolStats
	mu     sync.Mutex
}

func (p *fakePool) PoolStats() db.PoolStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}

func (p *fakePool) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.logged.Write(b)
}

// after returns what is logged at the next report when the stats change.
func (p *fakePool) after(change func(*db.PoolStats)) string {
	p.mu.Lock()
	change(&p.stats)
	p.mu.Unlock()
	time.Sleep(poolReportPeriod)
	synctest.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.logged.Reset()
	return p.logged.String()
}

func TestReportPool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := &fakePool{stats: db.PoolStats{WaitTime: time.Hour, GaveUp: 5, Max: 4}}
		go reportPool(t.Context(), popsocket.NewLogger(pool, popsocket.LogFormatJSON, 0), pool)
		synctest.Wait()
		if got := pool.after(func(s *db.PoolStats) { s.WaitTime += poolWaitLimit / 2 }); got != "" {
			t.Errorf("logged %s for waiting a little", got)
		}
		got := pool.after(func(s *db.PoolStats) { s.WaitTime, s.Waits = s.WaitTime+2*poolWaitLimit, 3 })
		if !strings.Contains(got, `"popsocket.db.pool.waits":3,"popsocket.db.pool.wait_ms":2000,"popsocket.db.pool.gave_up":0`) {
			t.Errorf("logged %q for waiting", got)
		}
		if got := pool.after(func(s *db.PoolStats) { s.GaveUp++ }); !strings.Contains(got, `"popsocket.db.pool.gave_up":1`) {
			t.Errorf("logged %q for giving up", got)
		}
		if got := pool.after(func(*db.PoolStats) {}); got != "" {
			t.Errorf("logged %s again", got)
		}
	})
}
