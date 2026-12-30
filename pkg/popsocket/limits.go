package popsocket

import (
	"context"
	"sync"
	"time"
)

// maxConnections is how many connections a user can have, which are all of their
// tabs and devices.
const maxConnections = 20

// limits slow down users that send a lot. They're for all connections of a user
// together, and allow bursts: every tab asks for the conversations at once after
// a restart, and messages that were written without a connection come together.
type limits struct {
	// received is for anything a user sends, including what can't be parsed.
	received *rateLimiter[int32]
	// messages also bounds what others receive from one user.
	messages *rateLimiter[int32]
	// convos is lower than received, because they can be large.
	convos *rateLimiter[int32]
	// typing is for what is dropped instead of slowed down.
	typing *rateLimiter[int32]

	connections map[int32]int
	mu          sync.Mutex
}

func newLimits() *limits {
	return &limits{
		received:    newRateLimiter[int32](20, 100),
		messages:    newRateLimiter[int32](5, 30),
		convos:      newRateLimiter[int32](2, 40),
		typing:      newRateLimiter[int32](2, 10),
		connections: make(map[int32]int),
	}
}

// connect reports whether the user can have another connection. If so, release
// has to be called when it's gone.
func (l *limits) connect(userID int32) (release func(), ok bool) {
	if l == nil {
		return func() {}, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.connections[userID] >= maxConnections {
		return nil, false
	}
	l.connections[userID]++
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.connections[userID]--; l.connections[userID] == 0 {
			delete(l.connections, userID)
		}
	}), true
}

// throttle waits until the user is within the limit. Nothing is lost: what they
// send in the meantime waits on their side of the connection. It reports whether
// they're still connected.
func (p *PopSocket) throttle(ctx context.Context, limiter *rateLimiter[int32], client client) bool {
	wait := limiter.take(client.ID(), time.Now())
	if wait <= 0 {
		return true
	}
	if c, ok := client.(*Client); ok && !c.throttled {
		c.throttled = true // Once is enough to know who it is.
		p.LogWarn("Slowing down client", "clientID", client.ID(), "connID", client.ConnID())
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// rateLimiter allows a number of actions per second for each key, and more than
// that in a burst. A nil one doesn't limit anything.
type rateLimiter[K comparable] struct {
	// used is when the burst of a key is completely available again.
	used     map[K]time.Time
	pruneAt  time.Time
	interval time.Duration
	burst    time.Duration
	mu       sync.Mutex
}

func newRateLimiter[K comparable](perSecond, burst int) *rateLimiter[K] {
	interval := time.Second / time.Duration(perSecond)
	return &rateLimiter[K]{
		used:     make(map[K]time.Time),
		interval: interval,
		burst:    interval * time.Duration(burst),
	}
}

// take counts an action, and returns how long to wait before doing it.
func (l *rateLimiter[K]) take(key K, now time.Time) time.Duration {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	used := l.next(key, now)
	l.used[key] = used
	return max(0, used.Sub(now)-l.burst)
}

// allow reports whether an action is within the limit, and only counts it if so.
func (l *rateLimiter[K]) allow(key K, now time.Time) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	used := l.next(key, now)
	if used.Sub(now) > l.burst {
		return false
	}
	l.used[key] = used
	return true
}

func (l *rateLimiter[K]) next(key K, now time.Time) time.Time {
	if now.After(l.pruneAt) {
		for key, used := range l.used {
			if !used.After(now) {
				delete(l.used, key)
			}
		}
		l.pruneAt = now.Add(time.Minute)
	}
	used := l.used[key]
	if used.Before(now) {
		used = now
	}
	return used.Add(l.interval)
}
