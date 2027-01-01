package popsocket

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const (
	// refreshPause is between two users, so that refreshing everyone doesn't hold up
	// anything else in the database. It's one at a time for the same reason.
	refreshPause = 20 * time.Millisecond

	// refreshTimeout is short, others wait for it.
	refreshTimeout = 2 * time.Second
)

// userSet can be used by several goroutines.
type userSet struct {
	users map[int32]struct{}
	mu    sync.Mutex
}

func (s *userSet) add(userIDs ...int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.users == nil {
		s.users = make(map[int32]struct{})
	}
	for _, userID := range userIDs {
		s.users[userID] = struct{}{}
	}
}

func (s *userSet) take() (userID int32, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for userID := range s.users {
		delete(s.users, userID)
		return userID, true
	}
	return 0, false
}

func (s *userSet) takeAll() []int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.users) == 0 {
		return nil
	}
	userIDs := make([]int32, 0, len(s.users))
	for userID := range s.users {
		userIDs = append(userIDs, userID)
	}
	s.users = nil
	return userIDs
}

// refreshes has the users that get their inbox without asking, because what they
// have can be wrong. kpoppop keeps the open conversation when one comes in.
type refreshes struct {
	// wake has something in it when there is a reason to look.
	wake chan struct{}
	// first is for what somebody is looking at right now.
	first, later userSet
	all          bool
	mu           sync.Mutex
}

func (r *refreshes) notify() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *refreshes) addFirst(userIDs ...int32) {
	r.first.add(userIDs...)
	r.notify()
}

func (r *refreshes) add(userIDs ...int32) {
	r.later.add(userIDs...)
	r.notify()
}

// everyone is for all users that are connected when it gets to them.
func (r *refreshes) everyone() {
	r.mu.Lock()
	r.all = true
	r.mu.Unlock()
	r.notify()
}

func (r *refreshes) take(connected func() []int32) (userID int32, ok bool) {
	r.mu.Lock()
	all := r.all
	r.all = false
	r.mu.Unlock()
	if all {
		r.later.add(connected()...)
	}
	if userID, ok = r.first.take(); ok {
		return userID, true
	}
	return r.later.take()
}

func (p *PopSocket) connectedUsers() []int32 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	userIDs := make([]int32, 0, len(p.clients))
	for userID := range p.clients {
		userIDs = append(userIDs, userID)
	}
	return userIDs
}

func (p *PopSocket) refreshInboxes(ctx context.Context) {
	refreshes := &p.instances.refreshes
	var failing outage
	for {
		userID, ok := refreshes.take(p.connectedUsers)
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-refreshes.wake:
			}
			continue
		}
		if !p.isConnected(userID) {
			continue
		}

		pause := refreshPause
		if err := p.refreshInbox(ctx, userID); err != nil {
			// They stay connected, and get it later.
			failing.failed(ctx, p.log(), "inbox refresh failed", err)
			refreshes.later.add(userID)
			pause = instanceRetryPeriod
		} else {
			failing.recovered(ctx, p.log(), "inbox refresh recovered")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

// refreshInbox sends the inbox to all tabs of the user.
func (p *PopSocket) refreshInbox(ctx context.Context, userID int32) error {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	p.log().LogAttrs(ctx, slog.LevelDebug, "inbox refreshed", userIDAttr(userID))
	return p.sendConvos(ctx, userID, func(encoded []byte) {
		for _, c := range p.clients[userID] {
			p.enqueue(c, encoded)
		}
	})
}
