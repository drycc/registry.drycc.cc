package geoip

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

// archive builds the MaxMind release layout: one top-level directory holding
// GeoLite2-Country.mmdb and auxiliary files.
func archive(t *testing.T, db []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := map[string][]byte{
		"GeoLite2-Country_20260101/COPYRIGHT.txt":         []byte("copyright"),
		"GeoLite2-Country_20260101/GeoLite2-Country.mmdb": db,
	}
	for name, data := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeExisting(t *testing.T, dir, content, version string) (dbPath, versionPath string) {
	t.Helper()
	dbPath = filepath.Join(dir, "GeoLite2-Country.mmdb")
	versionPath = dbPath + ".version"
	if err := os.WriteFile(dbPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(versionPath, []byte(version+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dbPath, versionPath
}

func newTestUpdater(t *testing.T, srv *httptest.Server, dest string) *Updater {
	t.Helper()
	u := &Updater{
		URL:        srv.URL,
		AccountID:  "account",
		LicenseKey: "license",
		Dest:       dest,
		Client:     srv.Client(),
		Log:        testLogger(),
	}
	u.validate = func(string) error { return nil }
	return u
}

func TestUpdaterRequiresCredentials(t *testing.T) {
	u := &Updater{Dest: filepath.Join(t.TempDir(), "GeoLite2-Country.mmdb"), Log: testLogger()}
	if _, err := u.UpdateOnce(context.Background()); err == nil || !strings.Contains(err.Error(), "MAXMIND") {
		t.Fatalf("error = %v, want missing MAXMIND credentials", err)
	}
}

func TestUpdaterSkipsUnchangedVersion(t *testing.T) {
	var downloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Last-Modified", "Mon, 05 Jan 2026 00:00:00 GMT")
			return
		}
		downloads.Add(1)
		t.Errorf("unexpected download for unchanged version")
	}))
	defer srv.Close()
	dest, _ := writeExisting(t, t.TempDir(), "old-db", "Mon, 05 Jan 2026 00:00:00 GMT")
	changed, err := newTestUpdater(t, srv, dest).UpdateOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("UpdateOnce reported a change for an unchanged version")
	}
	if got := downloads.Load(); got != 0 {
		t.Fatalf("download requests = %d, want 0", got)
	}
	if data, err := os.ReadFile(dest); err != nil || string(data) != "old-db" {
		t.Fatalf("database changed: %q, %v", data, err)
	}
}

func TestUpdaterDownloadsNewVersion(t *testing.T) {
	var headAuth, getAuth string
	payload := archive(t, []byte("new-db"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			headAuth = r.Header.Get("Authorization")
			w.Header().Set("Last-Modified", "Mon, 12 Jan 2026 00:00:00 GMT")
		case http.MethodGet:
			getAuth = r.Header.Get("Authorization")
			_, _ = w.Write(payload)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	dest, versionPath := writeExisting(t, dir, "old-db", "Mon, 05 Jan 2026 00:00:00 GMT")
	changed, err := newTestUpdater(t, srv, dest).UpdateOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("UpdateOnce did not report a change")
	}
	if got := string(mustRead(t, dest)); got != "new-db" {
		t.Fatalf("database = %q, want new-db", got)
	}
	if got := string(mustRead(t, versionPath)); got != "Mon, 12 Jan 2026 00:00:00 GMT\n" {
		t.Fatalf("version metadata = %q", got)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("account:license"))
	if headAuth != wantAuth || getAuth != wantAuth {
		t.Fatalf("authorization headers = %q, %q, want %q", headAuth, getAuth, wantAuth)
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Fatalf("database mode = %o, want 644", perm)
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, ".GeoLite2-Country-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v", leftovers)
	}
}

func TestUpdaterDoesNotForwardAuthAcrossRedirect(t *testing.T) {
	var originAuth, targetAuth atomic.Value
	payload := archive(t, []byte("new-db"))
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetAuth.Store(r.Header.Get("Authorization"))
		if r.Method == http.MethodHead {
			w.Header().Set("Last-Modified", "Mon, 12 Jan 2026 00:00:00 GMT")
			return
		}
		_, _ = w.Write(payload)
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originAuth.Store(r.Header.Get("Authorization"))
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	defer origin.Close()
	dest := filepath.Join(t.TempDir(), "GeoLite2-Country.mmdb")
	u := &Updater{
		URL:        origin.URL,
		AccountID:  "account",
		LicenseKey: "license",
		Dest:       dest,
		Client:     &http.Client{Timeout: 5 * time.Second},
		Log:        testLogger(),
	}
	u.validate = func(string) error { return nil }
	if _, err := u.UpdateOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := originAuth.Load().(string); !strings.HasPrefix(got, "Basic ") {
		t.Fatalf("origin authorization = %q, want Basic", got)
	}
	if got, _ := targetAuth.Load().(string); got != "" {
		t.Fatalf("redirect target received Authorization %q", got)
	}
}

func TestUpdaterPreservesDatabaseOnDownloadFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Last-Modified", "Mon, 12 Jan 2026 00:00:00 GMT")
			return
		}
		_, _ = w.Write([]byte("not a tarball"))
	}))
	defer srv.Close()
	dest, versionPath := writeExisting(t, t.TempDir(), "old-db", "Mon, 05 Jan 2026 00:00:00 GMT")
	if _, err := newTestUpdater(t, srv, dest).UpdateOnce(context.Background()); err == nil {
		t.Fatal("UpdateOnce accepted an invalid archive")
	}
	if got := string(mustRead(t, dest)); got != "old-db" {
		t.Fatalf("database = %q, want old-db", got)
	}
	if got := strings.TrimSpace(string(mustRead(t, versionPath))); got != "Mon, 05 Jan 2026 00:00:00 GMT" {
		t.Fatalf("version metadata = %q", got)
	}
}

func TestUpdaterRejectsInvalidDatabase(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Last-Modified", "Mon, 12 Jan 2026 00:00:00 GMT")
			return
		}
		_, _ = w.Write(archive(t, []byte("not a database")))
	}))
	defer srv.Close()
	dest, _ := writeExisting(t, t.TempDir(), "old-db", "Mon, 05 Jan 2026 00:00:00 GMT")
	u := newTestUpdater(t, srv, dest)
	u.validate = validateDatabase
	if _, err := u.UpdateOnce(context.Background()); err == nil {
		t.Fatal("UpdateOnce accepted a corrupt database")
	}
	if got := string(mustRead(t, dest)); got != "old-db" {
		t.Fatalf("database = %q, want old-db", got)
	}
}

func TestUpdaterMissingVersionHeaderFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			return
		}
		t.Error("unexpected download without a remote version")
	}))
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "GeoLite2-Country.mmdb")
	if _, err := newTestUpdater(t, srv, dest).UpdateOnce(context.Background()); err == nil {
		t.Fatal("UpdateOnce accepted a response without a version header")
	}
}

func TestUpdaterRunWithoutCredentialsWaitsForCancel(t *testing.T) {
	u := &Updater{Dest: filepath.Join(t.TempDir(), "GeoLite2-Country.mmdb"), Log: testLogger()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- u.Run(ctx) }()
	select {
	case err := <-done:
		t.Fatalf("Run returned before cancel: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not stop after cancel")
	}
}

func TestUpdaterRunDownloadsBeforeWaiting(t *testing.T) {
	downloaded := make(chan struct{}, 1)
	payload := archive(t, []byte("new-db"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Last-Modified", "Mon, 12 Jan 2026 00:00:00 GMT")
			return
		}
		_, _ = w.Write(payload)
		select {
		case downloaded <- struct{}{}:
		default:
		}
	}))
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "GeoLite2-Country.mmdb")
	u := newTestUpdater(t, srv, dest)
	u.Interval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- u.Run(ctx) }()
	select {
	case <-downloaded:
	case <-time.After(2 * time.Second):
		t.Fatal("initial update did not run")
	}
	// Give UpdateOnce time to rename the file before cancelling.
	deadline := time.Now().Add(time.Second)
	for {
		if _, err := os.Stat(dest); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("database was not written")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not stop after cancel")
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
