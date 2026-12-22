package probe

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testCache(now *time.Time) *Cache {
	return New(Config{
		TTLMissing: 10 * time.Minute,
		MaxMissing: 100,
		Threshold:  5,
		Cooldown:   30 * time.Second,
		Now:        func() time.Time { return *now },
	})
}

func TestPresentIsCachedForever(t *testing.T) {
	now := time.Unix(1000, 0)
	c := testCache(&now)
	var calls atomic.Int32
	fn := func(context.Context) Result { calls.Add(1); return Present }

	for i := 0; i < 3; i++ {
		if got := c.Probe(context.Background(), "m", "d", fn); got != Present {
			t.Fatalf("result = %v", got)
		}
	}
	now = now.Add(24 * time.Hour)
	c.Probe(context.Background(), "m", "d", fn)
	if calls.Load() != 1 {
		t.Fatalf("upstream probes = %d, want 1", calls.Load())
	}
}

func TestAbsentIsCachedForTenMinutes(t *testing.T) {
	now := time.Unix(1000, 0)
	c := testCache(&now)
	var calls atomic.Int32
	fn := func(context.Context) Result { calls.Add(1); return Absent }

	c.Probe(context.Background(), "m", "d", fn)
	now = now.Add(9 * time.Minute)
	c.Probe(context.Background(), "m", "d", fn)
	if calls.Load() != 1 {
		t.Fatalf("upstream probes = %d, want 1", calls.Load())
	}
	now = now.Add(2 * time.Minute)
	c.Probe(context.Background(), "m", "d", fn)
	if calls.Load() != 2 {
		t.Fatalf("upstream probes = %d, want 2 after expiry", calls.Load())
	}
}

func TestFailedIsNotCachedButCounts(t *testing.T) {
	now := time.Unix(1000, 0)
	c := testCache(&now)
	var calls atomic.Int32
	fn := func(context.Context) Result { calls.Add(1); return Failed }

	for i := 0; i < 5; i++ {
		if got := c.Probe(context.Background(), "m", "d", fn); got != Failed {
			t.Fatalf("result = %v", got)
		}
	}
	if calls.Load() != 5 {
		t.Fatalf("upstream probes = %d, want 5", calls.Load())
	}
	// The sixth probe is suppressed: the breaker is open.
	if got := c.Probe(context.Background(), "m", "d", fn); got != Failed {
		t.Fatalf("result = %v", got)
	}
	if calls.Load() != 5 {
		t.Fatalf("upstream probes = %d, want the sixth suppressed", calls.Load())
	}
	if !c.Open("m") {
		t.Fatal("breaker did not open after five failures")
	}
	if c.Open("m") == false {
		t.Fatal("breaker should be open")
	}
}

func Test404DoesNotTripBreaker(t *testing.T) {
	now := time.Unix(1000, 0)
	c := testCache(&now)
	for i := 0; i < 20; i++ {
		c.Probe(context.Background(), "m", "digest", func(context.Context) Result { return Absent })
	}
	if c.Open("m") {
		t.Fatal("404 responses opened the breaker")
	}
}

func TestRefusedDoesNotTripBreaker(t *testing.T) {
	now := time.Unix(1000, 0)
	c := testCache(&now)
	for i := 0; i < 20; i++ {
		c.Probe(context.Background(), "m", "digest", func(context.Context) Result { return Refused })
	}
	if c.Open("m") {
		t.Fatal("a 403 opened the breaker")
	}
}

func TestFailuresResetOnSuccess(t *testing.T) {
	now := time.Unix(1000, 0)
	c := testCache(&now)
	for i := 0; i < 4; i++ {
		c.Probe(context.Background(), "m", "digest", func(context.Context) Result { return Failed })
	}
	c.Probe(context.Background(), "m", "digest", func(context.Context) Result { return Present })
	if c.Open("m") {
		t.Fatal("breaker opened although the last probe succeeded")
	}
}

func TestCooldownThenSuccessCloses(t *testing.T) {
	now := time.Unix(1000, 0)
	c := testCache(&now)
	for i := 0; i < 5; i++ {
		c.Probe(context.Background(), "m", "digest", func(context.Context) Result { return Failed })
	}
	now = now.Add(31 * time.Second)
	release := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	go c.Probe(context.Background(), "m", "digest", func(context.Context) Result {
		once.Do(func() { close(started) })
		<-release
		return Present
	})
	<-started
	// The half-open breaker lets one probe through and holds the rest.
	if got := c.Probe(context.Background(), "m", "other-digest", func(context.Context) Result {
		t.Fatal("half-open breaker allowed a second probe")
		return Failed
	}); got != Failed {
		t.Fatalf("second probe = %v, want failed", got)
	}
	close(release)
	waitFor(t, func() bool { return !c.Open("m") })
	if c.Open("m") {
		t.Fatal("breaker stayed open after a successful probe")
	}
}

func TestCooldownThenFailureReopens(t *testing.T) {
	now := time.Unix(1000, 0)
	c := testCache(&now)
	for i := 0; i < 5; i++ {
		c.Probe(context.Background(), "m", "digest", func(context.Context) Result { return Failed })
	}
	now = now.Add(31 * time.Second)
	if got := c.Probe(context.Background(), "m", "digest", func(context.Context) Result { return Failed }); got != Failed {
		t.Fatalf("result = %v", got)
	}
	if !c.Open("m") {
		t.Fatal("failed half-open probe did not reopen the breaker")
	}
	now = now.Add(31 * time.Second)
	if got := c.Probe(context.Background(), "m", "digest", func(context.Context) Result { return Present }); got != Present {
		t.Fatalf("result after second cooldown = %v", got)
	}
	if c.Open("m") {
		t.Fatal("breaker stayed open after recovery")
	}
}

func TestConcurrentProbesMakeOneUpstreamRequest(t *testing.T) {
	now := time.Unix(1000, 0)
	c := testCache(&now)
	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	fn := func(context.Context) Result {
		once.Do(func() { close(started) })
		calls.Add(1)
		<-release
		return Present
	}

	var wg sync.WaitGroup
	results := make([]Result, 100)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = c.Probe(context.Background(), "m", "digest", fn)
		}(i)
	}
	<-started
	close(release)
	wg.Wait()

	waitFor(t, func() bool { return calls.Load() == 1 })
	if calls.Load() != 1 {
		t.Fatalf("upstream probes = %d, want 1", calls.Load())
	}
	for i, r := range results {
		if r != Present {
			t.Fatalf("goroutine %d saw %v", i, r)
		}
	}
}

// waitFor polls until cond holds, which only test code may do.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition not reached")
}

func TestAbsentCacheIsBounded(t *testing.T) {
	now := time.Unix(1000, 0)
	c := New(Config{TTLMissing: time.Minute, MaxMissing: 10, Threshold: 5, Cooldown: time.Second,
		Now: func() time.Time { return now }})
	for i := 0; i < 100; i++ {
		c.Probe(context.Background(), "m", time.Duration(i).String(), func(context.Context) Result { return Absent })
	}
	c.mu.Lock()
	size := len(c.missing)
	c.mu.Unlock()
	if size > 10 {
		t.Fatalf("missing cache holds %d entries, cap is 10", size)
	}
}

func TestWarmMakesPresentImmediately(t *testing.T) {
	now := time.Unix(1000, 0)
	c := testCache(&now)
	c.Warm("m", "digest")
	if got := c.Probe(context.Background(), "m", "digest", func(context.Context) Result {
		t.Fatal("warmed digest was probed upstream")
		return Failed
	}); got != Present {
		t.Fatalf("result = %v, want present", got)
	}
}

func TestProbeConcurrencyIsBoundedPerBackend(t *testing.T) {
	now := time.Unix(1000, 0)
	c := testCache(&now)
	var current, peak atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, MaxConcurrentPerBackend*2)
	fn := func(context.Context) Result {
		n := current.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		started <- struct{}{}
		<-release
		current.Add(-1)
		return Present
	}

	var wg sync.WaitGroup
	for i := 0; i < MaxConcurrentPerBackend*2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c.Probe(context.Background(), "m", time.Duration(i).String(), fn)
		}(i)
	}
	// Everything that can start has started; release and let the rest run.
	for i := 0; i < MaxConcurrentPerBackend; i++ {
		<-started
	}
	close(release)
	wg.Wait()
	if peak.Load() > MaxConcurrentPerBackend {
		t.Fatalf("peak concurrency = %d, want at most %d", peak.Load(), MaxConcurrentPerBackend)
	}
}
