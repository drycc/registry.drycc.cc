package mirror

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/drycc/signpost/internal/selection"
)

// HealthChecker probes every configured mirror on an interval and records the
// outcome in the shared health tracker.
type HealthChecker struct {
	// Targets returns the current mirrors; it is read on every tick so a reload
	// changes what is checked.
	Targets  func() map[string]Mirror
	Health   *selection.Health
	Client   *http.Client
	Interval time.Duration
	Timeout  time.Duration
	Log      *slog.Logger
}

// Run checks until ctx is done.
func (c *HealthChecker) Run(ctx context.Context) {
	ticker := time.NewTicker(c.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.CheckOnce(ctx)
		}
	}
}

// CheckOnce probes every mirror concurrently.
func (c *HealthChecker) CheckOnce(ctx context.Context) {
	var wg sync.WaitGroup
	for name, m := range c.Targets() {
		wg.Add(1)
		go func(name string, m Mirror) {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(ctx, c.Timeout)
			defer cancel()
			ok := m.Check(probeCtx, c.Client)
			before := c.Health.Healthy(name)
			c.Health.Observe(name, ok)
			if after := c.Health.Healthy(name); before != after {
				c.Log.Warn("mirror health changed", "mirror", name, "healthy", after)
			}
		}(name, m)
	}
	wg.Wait()
}
