package config

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type safeBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestWatchGeoIPReloadsOnDatabaseChange(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "GeoLite2-Country.mmdb")
	path := filepath.Join(dir, "routing.yaml")
	cfg := minimalRouting + `
geoip:
  country_db: ` + dbPath + `
`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	var logged safeBuffer
	m, err := NewManager(path, slog.New(slog.NewJSONHandler(&logged, nil)))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		m.WatchGeoIP(ctx, 10*time.Millisecond)
		close(done)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("WatchGeoIP did not stop after cancel")
		}
	}()

	time.Sleep(30 * time.Millisecond)
	if strings.Contains(logged.String(), "configuration reload failed") {
		t.Fatalf("reload attempted without a database change: %s", logged.String())
	}

	if err := writeFileAtomic(dbPath, []byte("not a database")); err != nil {
		t.Fatal(err)
	}
	waitForLog := func(want int) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if strings.Count(logged.String(), "configuration reload failed") >= want {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("reload log count did not reach %d: %s", want, logged.String())
	}
	waitForLog(1)

	time.Sleep(40 * time.Millisecond)
	if got := strings.Count(logged.String(), "configuration reload failed"); got != 1 {
		t.Fatalf("unchanged file triggered %d reloads, want 1: %s", got, logged.String())
	}

	if err := writeFileAtomic(dbPath, []byte("a different corrupt database")); err != nil {
		t.Fatal(err)
	}
	waitForLog(2)
}

// writeFileAtomic mirrors the updater: write a sibling temporary file and
// rename it over the target so a watcher never observes a partial file.
func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
