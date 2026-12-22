package selection

import "sync"

// Health tracks per-member health with failure and recovery thresholds.
// A member with no observation yet counts as healthy.
type Health struct {
	mu       sync.Mutex
	failures int
	recover  int
	states   map[string]*healthState
}

type healthState struct {
	healthy bool
	fails   int
	oks     int
}

// NewHealth returns a tracker that removes a member after failures consecutive
// failed checks and restores it after recover consecutive successful checks.
func NewHealth(failures, recover int) *Health {
	if failures <= 0 {
		failures = 3
	}
	if recover <= 0 {
		recover = 2
	}
	return &Health{failures: failures, recover: recover, states: make(map[string]*healthState)}
}

// Observe records one health check outcome.
func (h *Health) Observe(member string, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st, exists := h.states[member]
	if !exists {
		st = &healthState{healthy: true}
		h.states[member] = st
	}
	if ok {
		st.fails = 0
		st.oks++
		if !st.healthy && st.oks >= h.recover {
			st.healthy = true
		}
		return
	}
	st.oks = 0
	st.fails++
	if st.healthy && st.fails >= h.failures {
		st.healthy = false
	}
}

// Healthy reports whether member may be selected.
func (h *Health) Healthy(member string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	st, ok := h.states[member]
	if !ok {
		return true
	}
	return st.healthy
}
