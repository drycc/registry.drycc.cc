package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/drycc/signpost/internal/obs"
)

const (
	testManifestType   = "application/vnd.oci.image.manifest.v1+json"
	testManifestBody   = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`
	testManifestDigest = "sha256:" + "1111111111111111111111111111111111111111111111111111111111111111"
)

func manifestOrigin(t *testing.T) *p2 {
	t.Helper()
	return newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", testManifestType)
		w.Header().Set("Docker-Content-Digest", testManifestDigest)
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(testManifestBody))
		}
	}, nil)
}

func TestManifestByDigestCachedIndefinitely(t *testing.T) {
	f := manifestOrigin(t)
	url := "https://registry.example/v2/drycc/app/manifests/" + testManifestDigest

	for i := 0; i < 2; i++ {
		w := f.do(t, http.MethodGet, url, map[string]string{"Accept": testManifestType})
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		if w.Body.String() != testManifestBody {
			t.Fatalf("body = %q", w.Body.String())
		}
		if got := w.Header().Get("Content-Type"); got != testManifestType {
			t.Errorf("Content-Type = %q", got)
		}
		if got := w.Header().Get("Docker-Content-Digest"); got != testManifestDigest {
			t.Errorf("Docker-Content-Digest = %q", got)
		}
	}
	*f.now = f.now.Add(24 * time.Hour)
	w := f.do(t, http.MethodGet, url, nil)
	if w.Code != http.StatusOK || w.Body.String() != testManifestBody {
		t.Fatalf("after a day: %d %q", w.Code, w.Body.String())
	}
	if f.origin.count.Load() != 1 {
		t.Fatalf("origin requests = %d, want 1", f.origin.count.Load())
	}
	if got := f.origin.last(t); got.Header.Get("Accept") != testManifestType {
		t.Errorf("origin Accept = %q, want it forwarded", got.Header.Get("Accept"))
	}
}

func TestManifestByTagMappingCachedFor30s(t *testing.T) {
	f := manifestOrigin(t)
	url := "https://registry.example/v2/drycc/app/manifests/v1"

	for i := 0; i < 2; i++ {
		if w := f.do(t, http.MethodGet, url, nil); w.Code != http.StatusOK {
			t.Fatalf("status = %d", w.Code)
		}
	}
	if f.origin.count.Load() != 1 {
		t.Fatalf("origin requests = %d, want 1 within the tag TTL", f.origin.count.Load())
	}
	*f.now = f.now.Add(31 * time.Second)
	if w := f.do(t, http.MethodGet, url, nil); w.Code != http.StatusOK {
		t.Fatalf("status after TTL = %d", w.Code)
	}
	if f.origin.count.Load() != 2 {
		t.Fatalf("origin requests = %d, want 2 after the tag TTL", f.origin.count.Load())
	}
}

func TestManifestNeverRedirects(t *testing.T) {
	f := manifestOrigin(t)
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, ref := range []string{testManifestDigest, "v1"} {
			w := f.do(t, method, "https://registry.example/v2/drycc/app/manifests/"+ref, nil)
			if w.Code >= 300 && w.Code < 400 {
				t.Errorf("%s %s: redirect %d", method, ref, w.Code)
			}
			if w.Code != http.StatusOK {
				t.Errorf("%s %s: status = %d", method, ref, w.Code)
			}
		}
	}
}

func TestManifestHeadUsesCache(t *testing.T) {
	f := manifestOrigin(t)
	url := "https://registry.example/v2/drycc/app/manifests/" + testManifestDigest
	f.do(t, http.MethodGet, url, nil)
	w := f.do(t, http.MethodHead, url, nil)
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Fatalf("HEAD = %d with %d body bytes", w.Code, w.Body.Len())
	}
	if got := w.Header().Get("Docker-Content-Digest"); got != testManifestDigest {
		t.Errorf("Docker-Content-Digest = %q", got)
	}
	if f.origin.count.Load() != 1 {
		t.Errorf("origin requests = %d, want 1", f.origin.count.Load())
	}
}

func TestManifestPassesOriginChallengeThrough(t *testing.T) {
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="https://origin/token",service="origin"`)
		w.WriteHeader(http.StatusUnauthorized)
	}, nil)
	w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/manifests/v1", nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want the origin's 401", w.Code)
	}
	if w.Header().Get("WWW-Authenticate") == "" {
		t.Error("origin challenge was dropped")
	}
}

func TestManifestRefusesForeignRepository(t *testing.T) {
	f := manifestOrigin(t)
	w := f.do(t, http.MethodGet, "https://registry.example/v2/other/app/manifests/v1", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
	if f.origin.count.Load() != 0 {
		t.Error("foreign repository reached the origin")
	}
}

func TestManifestPutProxiesAndForwardsAuth(t *testing.T) {
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Content-Digest", testManifestDigest)
		w.WriteHeader(http.StatusCreated)
	}, nil)
	req := "https://registry.example/v2/drycc/app/manifests/v1"
	w := f.doWithBody(t, http.MethodPut, req, testManifestBody, map[string]string{
		"Authorization": "Bearer push-token",
		"Content-Type":  testManifestType,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", w.Code)
	}
	got := f.origin.last(t)
	if got.Method != http.MethodPut || got.Body != testManifestBody {
		t.Errorf("origin request = %s %q", got.Method, got.Body)
	}
	if got.Header.Get("Authorization") != "Bearer push-token" {
		t.Error("Authorization not forwarded")
	}
}

// doWithBody sends a request carrying a body.
func (f *p2) doWithBody(t *testing.T, method, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("X-Forwarded-Proto", "https")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)
	return w
}

func TestManifestPutEnqueuesBlobsForEveryTarget(t *testing.T) {
	const body = `{
	  "schemaVersion": 2,
	  "mediaType": "application/vnd.oci.image.manifest.v1+json",
	  "config": {"mediaType": "application/vnd.oci.image.config.v1+json", "digest": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "size": 10},
	  "layers": [
	    {"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "size": 20},
	    {"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", "size": 30}
	  ]
	}`
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Content-Digest", testManifestDigest)
		w.WriteHeader(http.StatusCreated)
	}, nil)
	f.handler.targets = func() []string { return []string{"t1", "t2"} }

	w := f.doWithBody(t, http.MethodPut, "https://registry.example/v2/drycc/app/manifests/v1", body,
		map[string]string{"Content-Type": testManifestType})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d", w.Code)
	}
	calls := f.enqueuer.all()
	// One manifest job and three blob jobs per target.
	if len(calls) != 8 {
		t.Fatalf("enqueued %d jobs, want 8: %+v", len(calls), calls)
	}
	seen := map[string]bool{}
	for _, c := range calls {
		seen[c.Kind+"|"+c.Target+"|"+c.Digest] = true
		if c.Repo != "drycc/app" || c.Priority != PriorityNormal {
			t.Errorf("unexpected job %+v", c)
		}
		if c.Kind == KindManifest && c.Tag != "v1" {
			t.Errorf("manifest job tag = %q, want v1", c.Tag)
		}
	}
	for _, digest := range []string{testManifestDigest,
		"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"} {
		for _, target := range []string{"t1", "t2"} {
			kind := KindBlob
			if digest == testManifestDigest {
				kind = KindManifest
			}
			if !seen[kind+"|"+target+"|"+digest] {
				t.Errorf("missing job %s %s %s", kind, target, digest)
			}
		}
	}
}

func TestManifestPutEnqueuesIndexChildren(t *testing.T) {
	const body = `{
	  "schemaVersion": 2,
	  "mediaType": "application/vnd.oci.image.index.v1+json",
	  "manifests": [
	    {"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", "size": 10},
	    {"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "size": 20}
	  ]
	}`
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Content-Digest", testManifestDigest)
		w.WriteHeader(http.StatusCreated)
	}, nil)
	f.handler.targets = func() []string { return []string{"t1"} }

	w := f.doWithBody(t, http.MethodPut, "https://registry.example/v2/drycc/app/manifests/v1", body,
		map[string]string{"Content-Type": "application/vnd.oci.image.index.v1+json"})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d", w.Code)
	}
	calls := f.enqueuer.all()
	if len(calls) != 3 {
		t.Fatalf("enqueued %d jobs, want 3: %+v", len(calls), calls)
	}
	for _, c := range calls {
		if c.Kind != KindManifest || c.Target != "t1" {
			t.Errorf("unexpected job %+v", c)
		}
	}
}

func TestLargeManifestIsServedWholeNotCached(t *testing.T) {
	previous := maxManifestSize
	maxManifestSize = 64
	t.Cleanup(func() { maxManifestSize = previous })

	payload := strings.Repeat("m", 500)
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", testManifestType)
		w.Header().Set("Docker-Content-Digest", testManifestDigest)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(payload))
	}, nil)
	url := "https://registry.example/v2/drycc/app/manifests/" + testManifestDigest
	for i := 0; i < 2; i++ {
		w := f.do(t, http.MethodGet, url, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d", w.Code)
		}
		if w.Body.Len() != len(payload) {
			t.Fatalf("body length = %d, want %d (truncated manifest)", w.Body.Len(), len(payload))
		}
	}
	if f.origin.count.Load() != 2 {
		t.Errorf("origin requests = %d, want 2 (an oversized manifest is not cached)", f.origin.count.Load())
	}
}

func TestLargeManifestPutIsForwardedWhole(t *testing.T) {
	previous := maxManifestSize
	maxManifestSize = 64
	t.Cleanup(func() { maxManifestSize = previous })

	payload := strings.Repeat("p", 500)
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}, nil)
	w := f.doWithBody(t, http.MethodPut, "https://registry.example/v2/drycc/app/manifests/v1", payload, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d", w.Code)
	}
	got := f.origin.last(t)
	if len(got.Body) != len(payload) {
		t.Fatalf("origin received %d bytes, want %d (truncated body)", len(got.Body), len(payload))
	}
}

func TestMetricsRefusesProxiedRequests(t *testing.T) {
	f := newP2(t, nil, nil)
	f.handler.metrics = obs.NewMetrics()
	// A request through the reverse proxy arrives from loopback but carries the
	// proxy's forwarding header.
	req := httptest.NewRequest(http.MethodGet, "https://registry.example/metrics", nil)
	req.RemoteAddr = "127.0.0.1:40000"
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("proxied /metrics = %d, want 404", w.Code)
	}

	// A direct loopback request without forwarding headers is served.
	req = httptest.NewRequest(http.MethodGet, "https://registry.example/metrics", nil)
	req.RemoteAddr = "127.0.0.1:40001"
	w = httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("direct /metrics = %d, want 200", w.Code)
	}
}

func TestManifestPutInvalidatesTagCache(t *testing.T) {
	var digest = "sha256:" + strings.Repeat("1", 64)
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", testManifestType)
		w.Header().Set("Docker-Content-Digest", digest)
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(digest))
		}
	}, nil)

	url := "https://registry.example/v2/drycc/app/manifests/v1"
	if w := f.do(t, http.MethodGet, url, nil); w.Code != http.StatusOK || w.Body.String() != digest {
		t.Fatalf("first GET = %d %q", w.Code, w.Body.String())
	}
	// A push of a new digest under the same tag must be visible immediately.
	digest = "sha256:" + strings.Repeat("2", 64)
	if w := f.doWithBody(t, http.MethodPut, url, digest, map[string]string{"Content-Type": testManifestType}); w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("PUT = %d", w.Code)
	}
	w := f.do(t, http.MethodGet, url, nil)
	if w.Code != http.StatusOK || w.Body.String() != digest {
		t.Fatalf("GET after push = %d %q, want the new digest", w.Code, w.Body.String())
	}
}

func TestOrigin5xxBecomes502(t *testing.T) {
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	if w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/manifests/v1", nil); w.Code != http.StatusBadGateway {
		t.Errorf("manifest GET from a failing origin = %d, want 502", w.Code)
	}
	if w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/tags/list", nil); w.Code != http.StatusBadGateway {
		t.Errorf("tags list from a failing origin = %d, want 502", w.Code)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	if w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+digest, nil); w.Code != http.StatusBadGateway {
		t.Errorf("blob GET from a failing origin = %d, want 502", w.Code)
	}
}

func TestCanceledClientDoesNotBlameMirror(t *testing.T) {
	f := newP2(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://objects.example/blob")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil).WithContext(ctx)
	req.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)

	if w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want the mirror redirect even though the client left", w.Code)
	}
	if !strings.HasPrefix(w.Header().Get("Location"), f.mirrorURL) {
		t.Fatalf("Location = %q, want the mirror", w.Header().Get("Location"))
	}
	if f.handler.Probes().Open("m1") {
		t.Fatal("a canceled client opened the breaker")
	}
}

func TestMetricsCarryRuleAndBackend(t *testing.T) {
	f := newP2(t, nil, nil)
	f.handler.metrics = obs.NewMetrics()
	if w := f.do(t, http.MethodGet, "https://registry.example/v2/drycc/app/blobs/"+testDigest, nil); w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d", w.Code)
	}
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "https://registry.example/metrics", nil)
	req.RemoteAddr = "127.0.0.1:40002"
	f.handler.ServeHTTP(recorder, req)
	body := recorder.Body.String()
	if !strings.Contains(body, `rule="rules[1]"`) {
		t.Errorf("request metrics carry no rule label:\n%s", body)
	}
	if !strings.Contains(body, `backend="m1"`) {
		t.Errorf("request metrics carry no backend label:\n%s", body)
	}
}
