package config

import (
	"log/slog"
	"sync"
	"sync/atomic"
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
