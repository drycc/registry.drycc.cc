package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drycc/signpost/internal/config"
)

type fakeEnqueuer struct {
	mu    sync.Mutex
	calls []EnqueueRequest
}

func (f *fakeEnqueuer) Enqueue(_ context.Context, req EnqueueRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	return nil
}

func (f *fakeEnqueuer) all() []EnqueueRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]EnqueueRequest(nil), f.calls...)
}

const routingWithMirror = `
info_url: https://example.org/info
privacy_url: https://example.org/privacy
origin:
  registry: %[1]s
  token_url: %[1]s/token
  allowed_repository_prefixes: ["drycc/"]
  signed_url_ttl: 4m
mirrors:
  m1:
    blob_base: %[2]s/sha256/
    weight: 50
  m2:
    blob_base: %[2]s/sha256/
    weight: 50
groups:
  domestic:
    strategy: primary-fallback
    members: [m1]
rules:
  - match: {ip_cidr: ["10.0.0.0/8"]}
    target: origin
  - match: MATCH
    target: domestic
`

// p2 is a fixture with a fake origin, a fake mirror and a controllable clock.
type p2 struct {
	handler   *Handler
	origin    *recorder
	mirror    *recorder
	originURL string
	mirrorURL string
	enqueuer  *fakeEnqueuer
	logs      *bytes.Buffer
	now       *time.Time
}

func newP2(t *testing.T, originHandler, mirrorHandler func(http.ResponseWriter, *http.Request)) *p2 {
	t.Helper()
	origin := &recorder{handler: originHandler}
	originServer := httptest.NewServer(origin)
	t.Cleanup(originServer.Close)

	mi := &recorder{handler: mirrorHandler}
	if mirrorHandler == nil {
		mi.handler = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }
	}
	mirrorServer := httptest.NewServer(mi)
	t.Cleanup(mirrorServer.Close)

	cfg, err := config.ParseRouting([]byte(fmt.Sprintf(routingWithMirror, originServer.URL, mirrorServer.URL)))
	if err != nil {
		t.Fatalf("test configuration: %v", err)
	}
	t.Cleanup(func() { _ = cfg.Close() })

	now := time.Unix(1700000000, 0)
	logs := &bytes.Buffer{}
	enqueuer := &fakeEnqueuer{}
	h := New(func() *config.Routing { return cfg },
		slog.New(slog.NewJSONHandler(logs, nil)),
		WithEnqueuer(enqueuer),
		WithClock(func() time.Time { return now }),
	)
	return &p2{
		handler: h, origin: origin, mirror: mi,
		originURL: originServer.URL, mirrorURL: mirrorServer.URL,
		enqueuer: enqueuer, logs: logs, now: &now,
	}
}

func (f *p2) do(t *testing.T, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)
	return w
}

var testDigest = "sha256:" + strings.Repeat("a", 64)

func TestBlobRedirectsToMirror(t *testing.T) {
	f := newP2(t, nil, nil)
	w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil)
	if w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want 307 (%s)", w.Code, w.Body.String())
	}
	location := w.Header().Get("Location")
	if !strings.HasPrefix(location, f.mirrorURL+"/sha256/"+strings.Repeat("a", 64)) {
		t.Fatalf("Location = %q, want the mirror URL", location)
	}
	if !strings.Contains(location, "rid=") {
		t.Errorf("Location %q carries no rid", location)
	}
	if got := f.mirror.last(t); got.Method != http.MethodHead || got.Path != "/sha256/"+strings.Repeat("a", 64) {
		t.Errorf("probe = %s %s, want HEAD on the blob", got.Method, got.Path)
	}
	if f.origin.count.Load() != 0 {
		t.Error("mirror hit reached the origin")
	}
}

func TestBlobHeadMirrorHitHasNoRedirect(t *testing.T) {
	f := newP2(t, nil, nil)
	w := f.do(t, http.MethodHead, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if w.Header().Get("Location") != "" {
		t.Errorf("HEAD returned a redirect: %q", w.Header().Get("Location"))
	}
	if got := w.Header().Get("Docker-Content-Digest"); got != testDigest {
		t.Errorf("Docker-Content-Digest = %q", got)
	}
	if f.origin.count.Load() != 0 {
		t.Error("mirror hit reached the origin")
	}
}

// A push checks an existing blob with HEAD; podman needs the size to skip the
// upload, so the mirror's Content-Length must be passed through.
func TestBlobHeadMirrorHitCarriesSize(t *testing.T) {
	f := newP2(t, nil, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "7")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
	})
	w := f.do(t, http.MethodHead, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if got := w.Header().Get("Content-Length"); got != "7" {
		t.Errorf("Content-Length = %q, want 7", got)
	}
	if got := w.Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Errorf("Content-Type = %q", got)
	}
	if f.origin.count.Load() != 0 {
		t.Error("mirror hit reached the origin")
	}
}

func TestBlobFallsBackToSignedURL(t *testing.T) {
	const signed = "https://objects.example/blob?X-Amz-Signature=abc"
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", signed)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil)
	if w.Code != http.StatusTemporaryRedirect || w.Header().Get("Location") != signed {
		t.Fatalf("response = %d %q, want 307 to the signed URL", w.Code, w.Header().Get("Location"))
	}
	if got := f.origin.last(t); got.Method != http.MethodGet {
		t.Errorf("origin method = %s, want GET to resolve the signed URL", got.Method)
	}
	calls := f.enqueuer.all()
	if len(calls) != 1 || calls[0].Priority != PriorityHigh || calls[0].Target != "m1" {
		t.Fatalf("enqueue = %+v, want one high-priority job for m1", calls)
	}
	if calls[0].Repo != "drycc/app" {
		t.Errorf("enqueued repo = %q", calls[0].Repo)
	}

	// The unsigned second request is answered from the signed URL cache.
	f.mirror.mu.Lock()
	probesBefore := len(f.mirror.requests)
	f.mirror.mu.Unlock()
	w = f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil)
	if w.Code != http.StatusTemporaryRedirect || w.Header().Get("Location") != signed {
		t.Fatalf("cached response = %d %q", w.Code, w.Header().Get("Location"))
	}
	if f.origin.count.Load() != 1 {
		t.Errorf("origin requests = %d, want 1 (signed URL cache hit)", f.origin.count.Load())
	}
	f.mirror.mu.Lock()
	probesAfter := len(f.mirror.requests)
	f.mirror.mu.Unlock()
	if probesAfter != probesBefore {
		t.Errorf("mirror was probed again for a cached absent digest (%d -> %d)", probesBefore, probesAfter)
	}
}

func TestSignedURLCacheExpires(t *testing.T) {
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://objects.example/blob")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil)
	*f.now = f.now.Add(4*time.Minute + time.Second)
	f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil)
	if f.origin.count.Load() != 2 {
		t.Fatalf("origin requests = %d, want 2 after the cache expired", f.origin.count.Load())
	}
}

func TestBlobHeadFallbackIsHead(t *testing.T) {
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	w := f.do(t, http.MethodHead, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want the origin's 200", w.Code)
	}
	all := f.origin.all()
	if len(all) != 1 || all[0].Method != http.MethodHead {
		t.Fatalf("origin requests = %+v, want exactly one HEAD", all)
	}
}

func TestBlobInvalidDigest(t *testing.T) {
	f := newP2(t, nil, nil)
	for _, digest := range []string{
		"sha256:zzzz",
		"sha512:" + strings.Repeat("a", 64),
		"sha256:" + strings.Repeat("A", 64),
	} {
		w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+digest, nil)
		if w.Code != http.StatusBadRequest {
			t.Errorf("digest %q: status = %d, want 400", digest, w.Code)
		}
	}
	if f.origin.count.Load() != 0 || f.mirror.count.Load() != 0 {
		t.Error("an invalid digest reached a backend")
	}
}

func TestBlobOriginUnreachable(t *testing.T) {
	f := newP2(t, nil, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	cfg, err := config.ParseRouting([]byte(fmt.Sprintf(routingWithMirror, "http://127.0.0.1:1", f.mirrorURL)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cfg.Close() }()
	f.handler.cfg = func() *config.Routing { return cfg }

	w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", w.Code)
	}
}

func TestBlobNeverInvents404(t *testing.T) {
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://objects.example/blob")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil)
	if w.Code == http.StatusNotFound {
		t.Fatalf("routing failure produced a 404")
	}
	if w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want the origin fallback", w.Code)
	}
}

func TestBreakerOpenSkipsMirrorAndSuppressesEnqueue(t *testing.T) {
	var mode atomic.Value
	mode.Store("500")
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://objects.example/blob")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}, func(w http.ResponseWriter, r *http.Request) {
		if mode.Load().(string) == "500" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	for i := 0; i < 5; i++ {
		if w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil); w.Code == http.StatusNotFound {
			t.Fatal("invented a 404")
		}
	}
	f.mirror.mu.Lock()
	probes := len(f.mirror.requests)
	f.mirror.mu.Unlock()
	if probes != 5 {
		t.Fatalf("mirror probes = %d, want 5", probes)
	}
	if !f.handler.Probes().Open("m1") {
		t.Fatal("breaker did not open after five failures")
	}

	// A new digest is not probed while the breaker is open, and no job is queued.
	other := "sha256:" + strings.Repeat("b", 64)
	if w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+other, nil); w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status with open breaker = %d, want origin fallback", w.Code)
	}
	f.mirror.mu.Lock()
	probes = len(f.mirror.requests)
	f.mirror.mu.Unlock()
	if probes != 5 {
		t.Errorf("open breaker probed the mirror again (%d probes)", probes)
	}
	if calls := f.enqueuer.all(); len(calls) != 0 {
		t.Errorf("open breaker enqueued %+v", calls)
	}

	// After the cooldown the mirror is probed once more; a 404 enqueues.
	mode.Store("404")
	*f.now = f.now.Add(31 * time.Second)
	if w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+other, nil); w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d", w.Code)
	}
	if calls := f.enqueuer.all(); len(calls) != 1 || calls[0].Digest != other {
		t.Fatalf("enqueue after recovery = %+v", calls)
	}
	if f.handler.Probes().Open("m1") {
		t.Fatal("breaker did not close after a definite answer")
	}
}

func TestOriginGroupGoesStraightToOrigin(t *testing.T) {
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://objects.example/blob")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}, nil)
	w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest,
		map[string]string{"X-Forwarded-For": "10.0.0.5"})
	if w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d", w.Code)
	}
	if f.mirror.count.Load() != 0 {
		t.Error("origin group probed a mirror")
	}
	if f.origin.count.Load() != 1 {
		t.Errorf("origin requests = %d, want 1", f.origin.count.Load())
	}
}

func TestLogsCarryTraceID(t *testing.T) {
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://objects.example/blob")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	const trace = "0123456789abcdef0123456789abcdef"
	w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest,
		map[string]string{"Authorization": "Bearer " + trace})
	if got := w.Header().Get("X-Request-Id"); got != trace {
		t.Fatalf("X-Request-Id = %q, want the trace id", got)
	}
	if !strings.Contains(f.logs.String(), trace) {
		t.Fatalf("logs do not carry the trace id: %s", f.logs.String())
	}
	if strings.Contains(f.logs.String(), "Bearer ") {
		t.Fatalf("logs contain a credential: %s", f.logs.String())
	}
}

func TestUnhealthyMirrorIsSkippedAndRestored(t *testing.T) {
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://objects.example/blob")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}, nil)
	health := f.handler.Health()
	for i := 0; i < 3; i++ {
		health.Observe("m1", false)
	}

	w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil)
	if w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want origin fallback", w.Code)
	}
	if f.mirror.count.Load() != 0 {
		t.Error("unhealthy mirror was probed")
	}
	if f.origin.count.Load() != 1 {
		t.Errorf("origin requests = %d, want 1", f.origin.count.Load())
	}

	for i := 0; i < 2; i++ {
		health.Observe("m1", true)
	}
	w = f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil)
	if w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status after recovery = %d", w.Code)
	}
	if f.mirror.count.Load() != 1 {
		t.Errorf("mirror probes after recovery = %d, want 1", f.mirror.count.Load())
	}
	if !strings.HasPrefix(w.Header().Get("Location"), f.mirrorURL) {
		t.Errorf("Location = %q, want the restored mirror", w.Header().Get("Location"))
	}
}

func TestOpenBreakerSkipsCachedPresentDigest(t *testing.T) {
	var mode atomic.Value
	mode.Store("200")
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://objects.example/blob")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}, func(w http.ResponseWriter, r *http.Request) {
		if mode.Load().(string) == "500" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	// The first digest is confirmed present and cached.
	w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil)
	if w.Code != http.StatusTemporaryRedirect || !strings.HasPrefix(w.Header().Get("Location"), f.mirrorURL) {
		t.Fatalf("first digest = %d %q, want the mirror", w.Code, w.Header().Get("Location"))
	}

	// Five failures on another digest open the breaker.
	mode.Store("500")
	other := "sha256:" + strings.Repeat("b", 64)
	for i := 0; i < 5; i++ {
		f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+other, nil)
	}
	if !f.handler.Probes().Open("m1") {
		t.Fatal("breaker did not open")
	}

	// The cached digest must now be skipped as well: the mirror is removed
	// from selection while the breaker is open.
	w = f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil)
	if w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status with open breaker = %d", w.Code)
	}
	if strings.HasPrefix(w.Header().Get("Location"), f.mirrorURL) {
		t.Fatalf("cached digest still redirected to a mirror with an open breaker: %q", w.Header().Get("Location"))
	}
	if f.origin.count.Load() == 0 {
		t.Error("request did not fall back to the origin")
	}
}
