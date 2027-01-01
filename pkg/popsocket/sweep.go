package popsocket

import (
	"context"
	"errors"
	"time"
)

const (
	// sessionCheckPeriod is how long a banned user can stay connected.
	sessionCheckPeriod = 3 * time.Second

	// pingPeriod is used when sessions are checked separately from pings.
	pingPeriod = 15 * time.Second

	// pingTimeout is long, because pongs are only read in between messages and
	// saving one can take a while.
	pingTimeout = 30 * time.Second
)

var errSessionExpired = errors.New("session expired")

// sessionRef is a session together with the user that connected with it.
type sessionRef struct {
	sid    string
	userID int32
}

// sessionSweeper is a SessionStore that can check many sessions at once. With
// other stores every connection checks its own.
type sessionSweeper interface {
	// invalidSessions returns the indexes of the sessions IsValid is false for.
	invalidSessions(ctx context.Context, refs []sessionRef) ([]int, error)
}

// sweepSessions disconnects users with an invalid session, with one query for
// all connections instead of one for each.
func (p *PopSocket) sweepSessions(ctx context.Context, store sessionSweeper, period time.Duration) {
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.sweepOnce(ctx, store)
		}
	}
}

func (p *PopSocket) sweepOnce(ctx context.Context, store sessionSweeper) {
	p.mu.RLock()
	clients := make([]*Client, 0, len(p.clients))
	refs := make([]sessionRef, 0, len(p.clients))
	for _, conns := range p.clients {
		for _, conn := range conns {
			if c, ok := conn.(*Client); ok && c.cancel != nil {
				clients = append(clients, c)
				refs = append(refs, sessionRef{c.SID, c.UserID})
			}
		}
	}
	p.mu.RUnlock()
	if len(refs) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	invalid, err := store.invalidSessions(ctx, refs)
	if err != nil {
		// Nobody is disconnected for it, the next sweep tries again.
		p.sweepOutage.failed(ctx, p.log(), "session sweep failed", err)
		return
	}
	p.sweepOutage.recovered(ctx, p.log(), "session sweep recovered")
	for _, i := range invalid {
		p.noteClosing(ctx, clients[i], closeSessionInvalid, nil)
		clients[i].cancel(errSessionExpired)
	}
}
