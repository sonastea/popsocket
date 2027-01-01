package main

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/sonastea/popsocket/pkg/db"
)

const (
	// healthTimeout is shorter than the timeout of the health check in Docker.
	healthTimeout = 2 * time.Second

	// healthPeriod is how long a result is used. Anyone can ask for it, and they
	// shouldn't be able to use up the connections to the database.
	healthPeriod = time.Second

	// poolReportPeriod is how often waiting for connections is logged, if at all.
	poolReportPeriod = time.Minute

	// poolWaitLimit is how long everyone together can wait for connections in that
	// time. Opening one counts too, which isn't a problem.
	poolWaitLimit = time.Second
)

// health responds whether the database is available, nothing works without it. The
// Valkey isn't part of it, messages also arrive without that.
type health struct {
	checkedAt time.Time
	err       error
	ping      func(context.Context) error
	mu        sync.Mutex
}

func (h *health) check(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.checkedAt.IsZero() && time.Since(h.checkedAt) < healthPeriod {
		return h.err
	}
	// Others use the result too, even when whoever asked for it is gone.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), healthTimeout)
	defer cancel()
	h.err = h.ping(ctx)
	h.checkedAt = time.Now()
	return h.err
}

func (h *health) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.check(r.Context()) != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("ok\n"))
}

// reportPool logs when connections to the database were waited for, until ctx is
// done. More of them or faster queries are needed then.
func reportPool(ctx context.Context, logger *slog.Logger, pool db.PoolReporter) {
	ticker := time.NewTicker(poolReportPeriod)
	defer ticker.Stop()
	last := pool.PoolStats()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		stats := pool.PoolStats()
		waited, gaveUp := stats.WaitTime-last.WaitTime, stats.GaveUp-last.GaveUp
		if waited >= poolWaitLimit || gaveUp > 0 {
			logger.LogAttrs(
				ctx, slog.LevelWarn, "waited for database connections",
				slog.Int64("popsocket.db.pool.waits", stats.Waits-last.Waits),
				slog.Int64("popsocket.db.pool.wait_ms", waited.Milliseconds()),
				slog.Int64("popsocket.db.pool.gave_up", gaveUp),
				slog.Int("popsocket.db.pool.in_use", int(stats.InUse)),
				slog.Int("popsocket.db.pool.max", int(stats.Max)),
			)
		}
		last = stats
	}
}
