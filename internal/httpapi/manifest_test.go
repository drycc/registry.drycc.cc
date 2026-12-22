package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
