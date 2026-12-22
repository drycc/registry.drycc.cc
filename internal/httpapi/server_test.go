package httpapi

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drycc/distribution/internal/config"
)

type recorded struct {
	Method        string
	Path          string
	RawQuery      string
	Header        http.Header
	Body          string
	ContentLength int64
}

// recorder is a fake origin that records every request it receives.
type recorder struct {
	mu       sync.Mutex
	requests []recorded
	handler  func(w http.ResponseWriter, r *http.Request)
	count    atomic.Int64
}

func (rec *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rec.mu.Lock()
	rec.requests = append(rec.requests, recorded{
		Method:        r.Method,
		Path:          r.URL.Path,
		RawQuery:      r.URL.RawQuery,
		Header:        r.Header.Clone(),
		Body:          string(body),
		ContentLength: r.ContentLength,
	})
	rec.mu.Unlock()
	rec.count.Add(1)
	if rec.handler != nil {
		rec.handler(w, r)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (rec *recorder) all() []recorded {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]recorded(nil), rec.requests...)
}

func (rec *recorder) last(t *testing.T) recorded {
	t.Helper()
	all := rec.all()
	if len(all) == 0 {
		t.Fatal("origin received no request")
	}
	return all[len(all)-1]
}

const routingTemplate = `
info_url: https://example.org/info
privacy_url: https://example.org/privacy
origin:
  registry: %[1]s
  token_url: %[1]s/token
  allowed_repository_prefix: "drycc/"
mirrors:
  a:
    blob_base: https://a.example/sha256/
    weight: 50
groups:
  domestic:
    strategy: sticky-round-robin
    members: [a]
rules:
  - match: MATCH
    target: domestic
`

type fixture struct {
	handler   *Handler
	origin    *recorder
	originURL string
	logs      *bytes.Buffer
}

func newFixture(t *testing.T, originHandler func(w http.ResponseWriter, r *http.Request)) *fixture {
	t.Helper()
	rec := &recorder{handler: originHandler}
	originServer := httptest.NewServer(rec)
	t.Cleanup(originServer.Close)

	cfg, err := config.ParseRouting([]byte(fmt.Sprintf(routingTemplate, originServer.URL)))
	if err != nil {
		t.Fatalf("test configuration: %v", err)
	}
	t.Cleanup(func() { _ = cfg.Close() })

	logs := &bytes.Buffer{}
	log := slog.New(slog.NewJSONHandler(logs, nil))
	h := New(func() *config.Routing { return cfg }, log)
	return &fixture{handler: h, origin: rec, originURL: originServer.URL, logs: logs}
}

// do sends a request to the handler as if it arrived through the reverse proxy.
func (f *fixture) do(t *testing.T, method, target string, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	req.Header.Set("X-Forwarded-Proto", "https")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)
	return w
}

func TestStaticRoutes(t *testing.T) {
	f := newFixture(t, nil)

	for _, tc := range []struct {
		path   string
		status int
		loc    string
	}{
		{"/", http.StatusTemporaryRedirect, "https://example.org/info"},
		{"/privacy", http.StatusTemporaryRedirect, "https://example.org/privacy"},
		{"/healthz", http.StatusOK, ""},
		{"/v2/_catalog", http.StatusNotFound, ""},
	} {
		w := f.do(t, http.MethodGet, "https://registry.example"+tc.path, "", nil)
		if w.Code != tc.status {
			t.Errorf("%s: status = %d, want %d", tc.path, w.Code, tc.status)
		}
		if tc.loc != "" && w.Header().Get("Location") != tc.loc {
			t.Errorf("%s: Location = %q, want %q", tc.path, w.Header().Get("Location"), tc.loc)
		}
	}
	if f.origin.count.Load() != 0 {
		t.Errorf("static routes reached the origin %d times", f.origin.count.Load())
	}
}

func TestBaseChallenge(t *testing.T) {
	f := newFixture(t, nil)
	for _, path := range []string{"/v2/", "/v2"} {
		w := f.do(t, http.MethodGet, "https://registry.example"+path, "", nil)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401", path, w.Code)
		}
		want := `Bearer realm="https://registry.example/token",service="registry.example"`
		if got := w.Header().Get("WWW-Authenticate"); got != want {
			t.Errorf("%s: WWW-Authenticate = %q, want %q", path, got, want)
		}
	}
}

func TestBaseWithBearer(t *testing.T) {
	f := newFixture(t, nil)
	w := f.do(t, http.MethodGet, "https://registry.example/v2/", "", map[string]string{
		"Authorization": "Bearer token",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if got := w.Header().Get("Docker-Distribution-API-Version"); got != "registry/2.0" {
		t.Errorf("Docker-Distribution-API-Version = %q", got)
	}
}

func TestTokenPassthrough(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"token":"abc"}`))
	})

	w := f.do(t, http.MethodGet,
		"https://registry.example/token?service=registry.example&scope=repository:drycc/app:pull",
		"", map[string]string{"Authorization": "Basic dXNlcjpwYXNz", "Accept": "application/json"})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	if w.Body.String() != `{"token":"abc"}` {
		t.Errorf("body = %q", w.Body.String())
	}
	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}

	got := f.origin.last(t)
	if got.Path != "/token" {
		t.Errorf("origin path = %q", got.Path)
	}
	if !strings.Contains(got.RawQuery, "service=") {
		t.Fatalf("origin query = %q", got.RawQuery)
	}
	q := strings.TrimPrefix(got.RawQuery, "service=")
	service, _, _ := strings.Cut(q, "&")
	if strings.Contains(service, "registry.example") {
		t.Errorf("service was not rewritten to the origin: %q", got.RawQuery)
	}
	if !strings.Contains(got.RawQuery, "scope=repository%3Adrycc%2Fapp%3Apull") {
		t.Errorf("scope was not forwarded: %q", got.RawQuery)
	}
	if got.Header.Get("Authorization") != "Basic dXNlcjpwYXNz" {
		t.Errorf("Authorization was not forwarded: %q", got.Header.Get("Authorization"))
	}
}

func TestTokenScopeRejected(t *testing.T) {
	f := newFixture(t, nil)
	for _, scope := range []string{
		"repository:other/app:pull",
		"repository:drycc/app:push",
		"repository:drycc/app:pull,delete",
		"repository:drycc/:pull",
		"registry:catalog:*",
	} {
		w := f.do(t, http.MethodGet, "https://registry.example/token?scope="+scope, "", nil)
		if w.Code != http.StatusForbidden {
			t.Errorf("scope %q: status = %d, want 403", scope, w.Code)
		}
	}
	if f.origin.count.Load() != 0 {
		t.Errorf("rejected scopes reached the origin %d times", f.origin.count.Load())
	}
}

func TestTokenAcceptsAllowedScopes(t *testing.T) {
	f := newFixture(t, nil)
	for _, scope := range []string{
		"repository:drycc/app:pull",
		"repository:drycc/app:pull,push",
		"repository:drycc/charts/workflow:pull",
	} {
		w := f.do(t, http.MethodGet, "https://registry.example/token?scope="+scope, "", nil)
		if w.Code != http.StatusOK {
			t.Errorf("scope %q: status = %d, want 200", scope, w.Code)
		}
	}
}

func TestTokenRateLimited(t *testing.T) {
	f := newFixture(t, nil)
	now := time.Unix(1700000000, 0)
	f.handler.limiter.now = func() time.Time { return now }

	limited := 0
	for i := 0; i < int(tokenBurst)+1; i++ {
		w := f.do(t, http.MethodGet, "https://registry.example/token", "", nil)
		if w.Code == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited != 1 {
		t.Fatalf("%d requests were limited, want 1", limited)
	}

	// A second later the bucket has refilled ten tokens.
	now = now.Add(time.Second)
	if w := f.do(t, http.MethodGet, "https://registry.example/token", "", nil); w.Code != http.StatusOK {
		t.Fatalf("status after refill = %d, want 200", w.Code)
	}
}

func TestTokenOriginUnreachable(t *testing.T) {
	f := newFixture(t, nil)
	// Point the client at a closed port.
	cfg, err := config.ParseRouting([]byte(fmt.Sprintf(routingTemplate, "http://127.0.0.1:1")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cfg.Close() }()
	f.handler.cfg = func() *config.Routing { return cfg }

	w := f.do(t, http.MethodGet, "https://registry.example/token", "", nil)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", w.Code)
	}
}

func TestUploadCreateRewritesLocation(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://origin.example/v2/drycc/app/blobs/uploads/u1?_state=abc")
		w.Header().Set("Docker-Upload-UUID", "u1")
		w.WriteHeader(http.StatusAccepted)
	})

	w := f.do(t, http.MethodPost, "https://registry.example/v2/drycc/app/blobs/uploads/", "", map[string]string{
		"Authorization": "Bearer token",
	})
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (%s)", w.Code, w.Body.String())
	}
	location := w.Header().Get("Location")
	if !strings.HasPrefix(location, "https://registry.example/v2/drycc/app/blobs/uploads/") {
		t.Fatalf("Location = %q, want this host", location)
	}
	if !strings.HasSuffix(location, "?_state=abc") {
		t.Errorf("Location = %q, want the origin state preserved", location)
	}
	if got := w.Header().Get("Docker-Upload-UUID"); got != "u1" {
		t.Errorf("Docker-Upload-UUID = %q", got)
	}
	if got := f.origin.last(t); got.Method != http.MethodPost || got.Path != "/v2/drycc/app/blobs/uploads/" {
		t.Errorf("origin request = %s %s", got.Method, got.Path)
	}
}

func TestUploadCreateRefusesForeignRepository(t *testing.T) {
	f := newFixture(t, nil)
	w := f.do(t, http.MethodPost, "https://registry.example/v2/other/app/blobs/uploads/", "", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
	if f.origin.count.Load() != 0 {
		t.Fatalf("foreign repository reached the origin %d times", f.origin.count.Load())
	}
}

func newSession(t *testing.T, f *fixture, repo, originURL string) string {
	t.Helper()
	id, err := f.handler.sessions.Add(repo, originURL)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestUploadPatchStreamsAndRewritesLocation(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/v2/drycc/app/blobs/uploads/u1?_state=next")
		w.Header().Set("Range", "0-2")
		w.WriteHeader(http.StatusAccepted)
	})
	id := newSession(t, f, "drycc/app", f.originURL+"/v2/drycc/app/blobs/uploads/u1")

	w := f.do(t, http.MethodPatch,
		"https://registry.example/v2/drycc/app/blobs/uploads/"+id+"?_state=abc", "abc",
		map[string]string{
			"Content-Type":  "application/octet-stream",
			"Content-Range": "0-2",
			"Authorization": "Bearer token",
		})
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (%s)", w.Code, w.Body.String())
	}
	got := f.origin.last(t)
	if got.Method != http.MethodPatch || got.Path != "/v2/drycc/app/blobs/uploads/u1" {
		t.Errorf("origin request = %s %s", got.Method, got.Path)
	}
	if got.RawQuery != "_state=abc" {
		t.Errorf("origin query = %q, want the client state", got.RawQuery)
	}
	if got.Body != "abc" || got.ContentLength != 3 {
		t.Errorf("origin body = %q (content-length %d)", got.Body, got.ContentLength)
	}
	if got.Header.Get("Content-Range") != "0-2" || got.Header.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("headers not forwarded: %v", got.Header)
	}
	if got.Header.Get("Authorization") != "Bearer token" {
		t.Errorf("Authorization not forwarded")
	}
	location := w.Header().Get("Location")
	if !strings.Contains(location, "https://registry.example/v2/drycc/app/blobs/uploads/"+id) {
		t.Errorf("Location = %q, want this host and the same session", location)
	}
	if !strings.HasSuffix(location, "?_state=next") {
		t.Errorf("Location = %q, want the rotated state", location)
	}
}

func TestUploadMultiPatchSequence(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	id := newSession(t, f, "drycc/app", f.originURL+"/v2/drycc/app/blobs/uploads/u1")

	bodies := []string{"one", "two", "three"}
	for _, body := range bodies {
		w := f.do(t, http.MethodPatch, "https://registry.example/v2/drycc/app/blobs/uploads/"+id, body, nil)
		if w.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", w.Code)
		}
	}
	all := f.origin.all()
	if len(all) != len(bodies) {
		t.Fatalf("%d origin requests, want %d", len(all), len(bodies))
	}
	for i, got := range all {
		if got.Body != bodies[i] {
			t.Errorf("request %d body = %q, want %q", i, got.Body, bodies[i])
		}
	}
}

func TestUploadPutComparesDigest(t *testing.T) {
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Content-Digest", digest)
		w.WriteHeader(http.StatusCreated)
	})
	id := newSession(t, f, "drycc/app", f.originURL+"/v2/drycc/app/blobs/uploads/u1")

	w := f.do(t, http.MethodPut,
		"https://registry.example/v2/drycc/app/blobs/uploads/"+id+"?digest="+digest, "body", nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", w.Code)
	}
	got := f.origin.last(t)
	if !strings.Contains(got.RawQuery, "digest="+digest) {
		t.Errorf("origin query = %q, want the digest", got.RawQuery)
	}
	if strings.Contains(f.logs.String(), `"level":"ERROR"`) {
		t.Errorf("matching digest logged an error: %s", f.logs.String())
	}
	// The session is finished.
	w = f.do(t, http.MethodPatch, "https://registry.example/v2/drycc/app/blobs/uploads/"+id, "more", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("status after completion = %d, want 404", w.Code)
	}
}

func TestUploadPutDigestMismatchLogged(t *testing.T) {
	const want = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const got = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Content-Digest", got)
		w.WriteHeader(http.StatusCreated)
	})
	id := newSession(t, f, "drycc/app", f.originURL+"/v2/drycc/app/blobs/uploads/u1")

	if w := f.do(t, http.MethodPut,
		"https://registry.example/v2/drycc/app/blobs/uploads/"+id+"?digest="+want, "body", nil); w.Code != http.StatusCreated {
		t.Fatalf("status = %d", w.Code)
	}
	logs := f.logs.String()
	if !strings.Contains(logs, `"level":"ERROR"`) || !strings.Contains(logs, "digest mismatch") {
		t.Fatalf("digest mismatch not logged at error: %s", logs)
	}
	if strings.Contains(logs, "Authorization") || strings.Contains(logs, "Bearer") {
		t.Errorf("logs contain a credential: %s", logs)
	}
}

func TestUploadUnknownSession(t *testing.T) {
	f := newFixture(t, nil)
	w := f.do(t, http.MethodPatch, "https://registry.example/v2/drycc/app/blobs/uploads/deadbeef", "x", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
	if f.origin.count.Load() != 0 {
		t.Fatal("unknown session reached the origin")
	}
}

func TestUploadSessionRepositoryMismatch(t *testing.T) {
	f := newFixture(t, nil)
	id := newSession(t, f, "drycc/other", f.originURL+"/v2/drycc/other/blobs/uploads/u1")
	w := f.do(t, http.MethodPatch, "https://registry.example/v2/drycc/app/blobs/uploads/"+id, "x", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
	if f.origin.count.Load() != 0 {
		t.Fatal("mismatched session reached the origin")
	}
}

func TestManifestPutProxied(t *testing.T) {
	f := newFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Content-Digest", "sha256:cccc")
		w.WriteHeader(http.StatusCreated)
	})
	w := f.do(t, http.MethodPut, "https://registry.example/v2/drycc/app/manifests/v1", `{"schemaVersion":2}`,
		map[string]string{
			"Content-Type":  "application/vnd.oci.image.manifest.v1+json",
			"Authorization": "Bearer token",
		})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", w.Code)
	}
	got := f.origin.last(t)
	if got.Path != "/v2/drycc/app/manifests/v1" || got.Body != `{"schemaVersion":2}` {
		t.Errorf("origin request = %s %s %q", got.Method, got.Path, got.Body)
	}
	if got.Header.Get("Authorization") != "Bearer token" {
		t.Error("Authorization not forwarded")
	}
	if got.Header.Get("Content-Type") != "application/vnd.oci.image.manifest.v1+json" {
		t.Errorf("Content-Type = %q", got.Header.Get("Content-Type"))
	}
}

func TestMethodNotAllowed(t *testing.T) {
	f := newFixture(t, nil)
	w := f.do(t, http.MethodDelete, "https://registry.example/v2/drycc/app/blobs/uploads/", "", nil)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", w.Code)
	}
	if w.Header().Get("Allow") == "" {
		t.Error("405 without an Allow header")
	}
}

func TestReadPathsAreNotFaked(t *testing.T) {
	f := newFixture(t, nil)
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, path := range []string{
		"/v2/drycc/app/manifests/v1",
		"/v2/drycc/app/blobs/" + digest,
		"/v2/drycc/app/tags/list",
	} {
		w := f.do(t, http.MethodGet, "https://registry.example"+path, "", nil)
		if w.Code == http.StatusNotFound {
			t.Errorf("%s: 404 must not be invented for a read path", path)
		}
		if w.Code != http.StatusNotImplemented {
			t.Errorf("%s: status = %d, want 501 until the phase that owns it", path, w.Code)
		}
	}
}
