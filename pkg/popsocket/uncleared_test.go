package popsocket

import (
	"runtime"
	"testing"
	"time"
)

// An outage doesn't start something for every user that got a message.
func TestConvosAreClearedTogether(t *testing.T) {
	const users = 2*clearBatchSize + 500
	server, cache := newTestCache(t)
	for userID := range int32(users) {
		if err := server.Set(convosKey(userID), "stale"); err != nil {
			t.Fatal(err)
		}
	}
	server.SetError("LOADING")
	p := &PopSocket{Valkey: cache}
	before := runtime.NumGoroutine()
	for userID := range int32(users) {
		p.clearConvosLater(userID)
	}
	if got := runtime.NumGoroutine() - before; got > 1 {
		t.Errorf("%d goroutines, want 1", got)
	}

	// Everyone is still there after an attempt that doesn't work.
	time.Sleep(clearRetryPeriod + 200*time.Millisecond)
	server.SetError("")
	waitFor(t, "everyone to be cleared", func() bool { return len(server.Keys()) == 0 })
	isClearing := func() bool {
		p.uncleared.mu.Lock()
		defer p.uncleared.mu.Unlock()
		return p.uncleared.clearing
	}
	waitFor(t, "it to stop", func() bool { return !isClearing() })

	// And it starts again when it has to.
	if err := server.Set(convosKey(1), "stale"); err != nil {
		t.Fatal(err)
	}
	p.clearConvosLater(1)
	waitFor(t, "the next one to be cleared", func() bool { return !server.Exists(convosKey(1)) })

	cache.Close()
	before = runtime.NumGoroutine()
	p.clearConvosLater(1)
	waitFor(t, "it to stop without a cache", func() bool { return runtime.NumGoroutine() <= before })
}

func TestUnclearedConvos(t *testing.T) {
	var u unclearedConvos
	now := time.Now()
	if !u.add(1, now.Add(time.Minute)) || u.add(2, now.Add(time.Hour)) {
		t.Error("want only the first one to start it")
	}
	u.add(2, now) // An earlier one doesn't make it expire sooner
	if got := u.take(now.Add(time.Minute)); len(got) != 1 || got[2] != now.Add(time.Hour) {
		t.Errorf("take() = %v, want only who can still have stale convos", got)
	}
	if u.add(3, now.Add(time.Minute)) {
		t.Error("started it again before it stopped")
	}
	if got := u.take(now.Add(time.Hour)); len(got) != 0 {
		t.Errorf("take() = %v, want nobody", got)
	}
	if !u.add(4, now.Add(2*time.Hour)) {
		t.Error("nothing tries again after it stopped")
	}
}
