package popsocket

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	mock_db "github.com/sonastea/popsocket/internal/mock/db"
)

// slowQuery takes a second, and returns how many there were before it started.
func slowQuery(queries *atomic.Int32) func(context.Context) ([]byte, error) {
	return func(ctx context.Context) ([]byte, error) {
		n := queries.Add(1)
		select {
		case <-time.After(time.Second):
			return []byte(strconv.Itoa(int(n))), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func TestFlightsAreShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			flights convosFlights
			queries atomic.Int32
		)
		results := make(chan string, 21)
		ask := func(userID int32) {
			encoded, err := flights.do(t.Context(), userID, slowQuery(&queries))
			if err != nil {
				t.Error(err)
			}
			results <- string(encoded)
		}
		go ask(1)
		synctest.Wait()
		// What is running can be from before something they know about.
		for range 19 {
			go ask(1)
		}
		synctest.Wait()
		if got := queries.Load(); got != 1 {
			t.Fatalf("%d queries at once, want 1", got)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := <-results; got != "1" || len(results) != 0 {
			t.Fatalf("got %q and %d others, want only the first one to have a result", got, len(results))
		}
		go ask(2) // Doesn't wait for somebody else
		synctest.Wait()
		if got := queries.Load(); got != 3 {
			t.Errorf("%d queries, want 2 for the first user and 1 for the other", got)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		shared := 0
		for range 20 {
			if <-results == "2" {
				shared++
			}
		}
		if shared != 19 {
			t.Errorf("%d got the second result, want 19", shared)
		}
		if len(flights.users) != 0 {
			t.Errorf("%d users are left", len(flights.users))
		}
	})
}

func TestFlightIsCancelledWithoutWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			flights convosFlights
			queries atomic.Int32
		)
		first, leaveFirst := context.WithCancel(t.Context())
		second, leaveSecond := context.WithCancel(t.Context())
		third, leaveThird := context.WithCancel(t.Context())
		errs := make(chan error, 3)
		for _, ctx := range []context.Context{first, second, third} {
			go func() {
				_, err := flights.do(ctx, 1, slowQuery(&queries))
				errs <- err
			}()
			synctest.Wait()
		}

		// The second one started the next flight, and the third one still wants it.
		leaveSecond()
		leaveFirst()
		synctest.Wait()
		for range 2 {
			if err := <-errs; !errors.Is(err, context.Canceled) {
				t.Errorf("got %v, want it to be cancelled", err)
			}
		}
		if got := queries.Load(); got != 2 {
			t.Fatalf("%d queries, want the next one to start right away", got)
		}
		time.Sleep(time.Second)
		if err := <-errs; err != nil {
			t.Errorf("cancelled by somebody else: %v", err)
		}
		leaveThird()
		synctest.Wait()
		if len(flights.users) != 0 {
			t.Errorf("%d users are left", len(flights.users))
		}
	})
}

// Also without a cache, that's when it matters most.
func TestTabsShareQueries(t *testing.T) {
	server, cache := newTestCache(t)
	server.SetError("ERR unavailable")
	captureLogger(t, 0)
	var queries atomic.Int32
	release := make(chan struct{})
	database := mock_db.New(t)
	database.SendBatchFunc = func(context.Context, *pgx.Batch) pgx.BatchResults {
		queries.Add(1)
		<-release
		return &fakeBatch{}
	}
	store := NewMessageStore(cache, database)
	errs := make(chan error, maxConnections)
	for range maxConnections {
		go func() {
			_, err := store.encodedConvos(t.Context(), 1)
			errs <- err
		}()
	}
	waitFor(t, "all tabs to ask", func() bool {
		store.flights.mu.Lock()
		defer store.flights.mu.Unlock()
		user := store.flights.users[1]
		return user != nil && user.running != nil && user.next != nil &&
			user.running.waiters+user.next.waiters == maxConnections && queries.Load() == 1
	})
	close(release)
	for range maxConnections {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if got := queries.Load(); got != 2 {
		t.Errorf("%d queries for %d tabs, want 2", got, maxConnections)
	}
}
