// Package probe answers whether a mirror holds a digest. It combines an
// existence cache, singleflight and a per-mirror breaker.
package probe

import (
	"context"
	"sync"
	"time"
)

// Result is the outcome of one mirror probe.
type Result int

const (
	// Present means the mirror served the blob (2xx).
	Present Result = iota
	// Absent means the mirror answered 404.
	Absent
	// Failed means the probe gave no answer: a network error, a 5xx or a 429.
	// Failures are not cached and count toward the breaker.
	Failed
	// Refused means the mirror answered with another 4xx. It is not present,
	// it is not cached, and it does not count toward the breaker.
	Refused
)

// String renders a result for logs.
func (r Result) String() string {
	switch r {
	case Present:
		return "present"
	case Absent:
		return "absent"
	case Failed:
		return "failed"
	case Refused:
		return "refused"
	}
	return "unknown"
}

// Config carries the cache and breaker settings.
type Config struct {
	TTLMissing time.Duration
	MaxMissing int
	Threshold  int
	Cooldown   time.Duration
	Now        func() time.Time
}

// Cache is the shared existence cache. It is safe for concurrent use.
type Cache struct {
	cfg Config

	mu       sync.Mutex
	present  map[string]struct{}
	missing  map[string]time.Time
	breakers map[string]*breaker
	inflight map[string]*call
	sem      map[string]chan struct{}
}

// MaxConcurrentPerBackend bounds how many probes one mirror may see at once.
const MaxConcurrentPerBackend = 32

type call struct {
	done   chan struct{}
	result Result
}

// New returns a cache with the given settings.
func New(cfg Config) *Cache {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Threshold <= 0 {
		cfg.Threshold = 5
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = 30 * time.Second
	}
	if cfg.TTLMissing <= 0 {
		cfg.TTLMissing = 10 * time.Minute
	}
	if cfg.MaxMissing <= 0 {
		cfg.MaxMissing = 10000
	}
	return &Cache{
		cfg:      cfg,
		present:  make(map[string]struct{}),
		missing:  make(map[string]time.Time),
		breakers: make(map[string]*breaker),
		inflight: make(map[string]*call),
		sem:      make(map[string]chan struct{}),
	}
}

// Lookup answers from the cache without probing.
func (c *Cache) Lookup(backend, digest string) (Result, bool) {
	key := backend + "\x00" + digest
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lookupLocked(key)
}

func (c *Cache) lookupLocked(key string) (Result, bool) {
	if _, ok := c.present[key]; ok {
		return Present, true
	}
	if expiry, ok := c.missing[key]; ok {
		if c.cfg.Now().Before(expiry) {
			return Absent, true
		}
		delete(c.missing, key)
	}
	return Failed, false
}

// Warm records a confirmed present result, for example after the sync worker
// wrote the object.
func (c *Cache) Warm(backend, digest string) {
	key := backend + "\x00" + digest
	c.mu.Lock()
	defer c.mu.Unlock()
	c.present[key] = struct{}{}
	delete(c.missing, key)
}

// Open reports whether the breaker for backend is open.
func (c *Cache) Open(backend string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.breakerLocked(backend).stateAt(c.cfg.Now(), c.cfg.Cooldown) == stateOpen
}

// Probe answers from the cache, or runs fn once for concurrent callers of the
// same digest. It never calls fn when the breaker is open.
func (c *Cache) Probe(ctx context.Context, backend, digest string, fn func(context.Context) Result) Result {
	key := backend + "\x00" + digest

	c.mu.Lock()
	if result, ok := c.lookupLocked(key); ok {
		c.mu.Unlock()
		return result
	}
	if !c.breakerLocked(backend).allow(c.cfg.Now(), c.cfg.Cooldown) {
		c.mu.Unlock()
		return Failed
	}
	if pending, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-pending.done:
			return pending.result
		case <-ctx.Done():
			return Failed
		}
	}
	pending := &call{done: make(chan struct{})}
	c.inflight[key] = pending
	c.mu.Unlock()

	// At most MaxConcurrentPerBackend probes reach one mirror at a time.
	semaphore := c.semaphore(backend)
	semaphore <- struct{}{}
	result := fn(ctx)
	<-semaphore

	c.mu.Lock()
	pending.result = result
	c.recordLocked(backend, key, result)
	delete(c.inflight, key)
	c.mu.Unlock()
	close(pending.done)
	return result
}

func (c *Cache) recordLocked(backend, key string, result Result) {
	b := c.breakerLocked(backend)
	switch result {
	case Present:
		c.present[key] = struct{}{}
		delete(c.missing, key)
		b.succeed()
	case Absent:
		c.putMissingLocked(key)
		b.succeed()
	case Refused:
		b.succeed()
	case Failed:
		b.fail(c.cfg.Now(), c.cfg.Threshold)
	}
}

func (c *Cache) putMissingLocked(key string) {
	if len(c.missing) >= c.cfg.MaxMissing {
		// The cache is a hint; dropping it costs probes, never correctness.
		now := c.cfg.Now()
		for k, expiry := range c.missing {
			if !now.Before(expiry) {
				delete(c.missing, k)
			}
		}
		if len(c.missing) >= c.cfg.MaxMissing {
			c.missing = make(map[string]time.Time)
		}
	}
	c.missing[key] = c.cfg.Now().Add(c.cfg.TTLMissing)
}

func (c *Cache) semaphore(backend string) chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	sem, ok := c.sem[backend]
	if !ok {
		sem = make(chan struct{}, MaxConcurrentPerBackend)
		c.sem[backend] = sem
	}
	return sem
}

func (c *Cache) breakerLocked(backend string) *breaker {
	b, ok := c.breakers[backend]
	if !ok {
		b = &breaker{}
		c.breakers[backend] = b
	}
	return b
}

type state int

const (
	stateClosed state = iota
	stateOpen
	stateHalfOpen
)

type breaker struct {
	state         state
	failures      int
	openedAt      time.Time
	probeInFlight bool
}

func (b *breaker) stateAt(now time.Time, cooldown time.Duration) state {
	if b.state == stateOpen && !now.Before(b.openedAt.Add(cooldown)) {
		return stateHalfOpen
	}
	return b.state
}

func (b *breaker) allow(now time.Time, cooldown time.Duration) bool {
	switch b.stateAt(now, cooldown) {
	case stateClosed:
		return true
	case stateOpen:
		return false
	default: // half-open
		b.state = stateHalfOpen
		if b.probeInFlight {
			return false
		}
		b.probeInFlight = true
		return true
	}
}

func (b *breaker) succeed() {
	b.state = stateClosed
	b.failures = 0
	b.probeInFlight = false
}

func (b *breaker) fail(now time.Time, threshold int) {
	switch b.state {
	case stateHalfOpen:
		b.state = stateOpen
		b.openedAt = now
		b.probeInFlight = false
		b.failures = threshold
	case stateClosed:
		b.failures++
		if b.failures >= threshold {
			b.state = stateOpen
			b.openedAt = now
		}
	}
}
