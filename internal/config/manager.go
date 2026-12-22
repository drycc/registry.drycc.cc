package config

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Manager holds the current routing configuration and swaps it on reload.
// A failed reload keeps the previous configuration.
type Manager struct {
	path string
	log  *slog.Logger
	cur  atomic.Pointer[Routing]
	mu   sync.Mutex
}

// NewManager loads the initial configuration. A process never starts with an
// invalid configuration.
func NewManager(path string, log *slog.Logger) (*Manager, error) {
	r, err := LoadRouting(path)
	if err != nil {
		return nil, err
	}
	m := &Manager{path: path, log: log}
	m.cur.Store(r)
	return m, nil
}

// Current returns the configuration in use.
func (m *Manager) Current() *Routing { return m.cur.Load() }

// WatchGeoIP polls the configured GeoIP database files and reloads the routing
// configuration when either file appears or is replaced. An updater can write
// a new database without signalling the process. A file that did not exist at
// startup is watched so a first download is picked up as well.
func (m *Manager) WatchGeoIP(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	states := m.geoIPStates()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		cur := m.Current()
		next := make(map[string]fileState, 2)
		changed := false
		for _, path := range []string{cur.GeoIP.CountryDB, cur.GeoIP.ASNPath} {
			if path == "" {
				continue
			}
			state := statFile(path)
			next[path] = state
			if previous, seen := states[path]; seen && previous != state {
				changed = true
			}
		}
		if changed {
			m.log.Info("geoip database changed; reloading configuration", "path", m.path)
			_ = m.Reload()
		}
		states = next
	}
}

type fileState struct {
	exists  bool
	size    int64
	modTime int64
}

func statFile(path string) fileState {
	info, err := os.Stat(path)
	if err != nil {
		return fileState{}
	}
	return fileState{exists: true, size: info.Size(), modTime: info.ModTime().UnixNano()}
}

func (m *Manager) geoIPStates() map[string]fileState {
	cur := m.Current()
	states := make(map[string]fileState, 2)
	for _, path := range []string{cur.GeoIP.CountryDB, cur.GeoIP.ASNPath} {
		if path != "" {
			states[path] = statFile(path)
		}
	}
	return states
}

// Reload re-reads the file. On failure the previous configuration stays active
// and the error is logged at error level.
func (m *Manager) Reload() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := LoadRouting(m.path)
	if err != nil {
		m.log.Error("configuration reload failed; keeping previous configuration",
			"path", m.path, "error", err)
		return err
	}
	// The replaced GeoIP readers are left mapped; reloads are rare and closing
	// them while a request still holds the old configuration would race.
	m.cur.Store(r)
	m.log.Info("configuration reloaded", "path", m.path, "rules", len(r.Rules), "groups", len(r.Groups))
	return nil
}
