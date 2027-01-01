package popsocket

import (
	"context"
	"sync"
)

// convosFlights shares queries for the convos of a user, all of their tabs ask for
// the same ones at once after a restart.
//
// Somebody never gets convos that were already being queried when they asked.
// Those can be from before a message that they have, which would disappear. They
// wait for the next ones instead, together with everyone else who does.
type convosFlights struct {
	users map[int32]*userFlights
	mu    sync.Mutex
}

// userFlights are the queries for a user, of which one runs at a time.
type userFlights struct {
	running, next *convosFlight
}

type convosFlight struct {
	// ctx has the values of whoever asked first, and isn't cancelled with them.
	ctx context.Context
	err error
	// cancel is nil until it runs.
	cancel  context.CancelFunc
	done    chan struct{}
	encoded []byte
	waiters int
}

// do returns what query does, which is shared and can't be changed. It's cancelled
// when nobody waits for it anymore.
func (f *convosFlights) do(ctx context.Context, userID int32, query func(context.Context) ([]byte, error)) ([]byte, error) {
	f.mu.Lock()
	user := f.users[userID]
	if user == nil {
		if f.users == nil {
			f.users = make(map[int32]*userFlights)
		}
		user = &userFlights{}
		f.users[userID] = user
	}
	if user.next == nil {
		user.next = &convosFlight{ctx: context.WithoutCancel(ctx), done: make(chan struct{})}
	}
	flight := user.next
	flight.waiters++
	if user.running == nil {
		f.startNext(userID, user, query)
	}
	f.mu.Unlock()

	select {
	case <-flight.done:
		return flight.encoded, flight.err
	case <-ctx.Done():
		f.mu.Lock()
		defer f.mu.Unlock()
		if flight.waiters--; flight.waiters == 0 && flight.cancel != nil {
			flight.cancel()
		}
		return nil, ctx.Err()
	}
}

// startNext has to be called with the lock, when nothing is running.
func (f *convosFlights) startNext(userID int32, user *userFlights, query func(context.Context) ([]byte, error)) {
	flight := user.next
	user.running, user.next = flight, nil
	if flight == nil || flight.waiters == 0 {
		delete(f.users, userID)
		return
	}
	ctx, cancel := context.WithTimeout(flight.ctx, queryTimeout)
	flight.cancel = cancel
	go func() {
		defer cancel()
		flight.encoded, flight.err = query(ctx)
		close(flight.done)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.startNext(userID, user, query)
	}()
}
