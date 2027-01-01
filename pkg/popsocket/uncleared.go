package popsocket

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/valkey-io/valkey-go"
)

const (
	// clearRetryPeriod is how long to wait before clearing the cache again. Stale
	// convos can be seen that much longer after an outage.
	clearRetryPeriod = time.Second

	// clearBatchSize is how many users are cleared in a single round trip.
	clearBatchSize = 1000
)

// unclearedConvos has the users whose cached convos still have to be removed, and
// until when those can be there.
type unclearedConvos struct {
	users map[int32]time.Time
	mu    sync.Mutex
	// clearing is whether something tries again, which is for all users together.
	clearing bool
}

// add reports whether nothing tries again yet, which the caller has to start then.
func (u *unclearedConvos) add(userID int32, until time.Time) (start bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.users == nil {
		u.users = make(map[int32]time.Time)
	}
	// A later message makes it stale again.
	if until.After(u.users[userID]) {
		u.users[userID] = until
	}
	start = !u.clearing
	u.clearing = true
	return start
}

// take returns everyone that is left. When that is nobody, whoever called it has to
// stop. Those that are added after this need their own attempt.
func (u *unclearedConvos) take(now time.Time) map[int32]time.Time {
	u.mu.Lock()
	defer u.mu.Unlock()
	users := u.users
	u.users = nil
	for userID, until := range users {
		if !until.After(now) {
			delete(users, userID)
		}
	}
	u.clearing = len(users) > 0
	return users
}

// clearConvosLater tries again until it works, or what was cached has expired.
func (p *PopSocket) clearConvosLater(userID int32) {
	if p.uncleared.add(userID, time.Now().Add(convosTTL)) {
		go p.clearUncleared()
	}
}

// clearUncleared tries everyone that is left once per period, until nobody is.
func (p *PopSocket) clearUncleared() {
	for {
		time.Sleep(clearRetryPeriod)
		users := p.uncleared.take(time.Now())
		if len(users) == 0 {
			return
		}
		for batch := range slices.Chunk(slices.Collect(maps.Keys(users)), clearBatchSize) {
			err := p.clearBatch(batch, users)
			if errors.Is(err, valkey.ErrClosing) {
				return
			}
			if err != nil {
				break // The others wouldn't work either.
			}
		}
		for userID, until := range users {
			p.uncleared.add(userID, until)
		}
	}
}

// clearBatch removes the convos and leases of a batch, and whoever that worked
// for from users. It returns the first error.
func (p *PopSocket) clearBatch(batch []int32, users map[int32]time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), cacheTimeout)
	defer cancel()
	cmds := make([]valkey.Completed, len(batch))
	for i, userID := range batch {
		cmds[i] = p.Valkey.B().Del().Key(convosKey(userID), convosLeaseKey(userID)).Build()
	}
	var failed error
	for i, result := range p.Valkey.DoMulti(ctx, cmds...) {
		if err := result.Error(); err == nil {
			delete(users, batch[i])
		} else if failed == nil {
			failed = err
		}
	}
	return failed
}
