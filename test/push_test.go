//go:build integration

// Package test holds the harnesses that need more than a unit test: the push
// regression harness here, and the object-storage paths added with the sync
// worker. None of it runs under make test.
package test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/drycc/distribution/internal/config"
	"github.com/drycc/distribution/internal/httpapi"
)

type originRecorder struct {
	mu       sync.Mutex
	requests []originRequest
}

type originRequest struct {
	Method   string
	Path     string
	RawQuery string
	Body     string
	Auth     string
}

func (o *originRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	o.mu.Lock()
	o.requests = append(o.requests, originRequest{
		Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery,
		Body: string(body), Auth: r.Header.Get("Authorization"),
	})
	o.mu.Unlock()

	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/"):
		w.Header().Set("Location", r.URL.Path+"s1?_state=state-1")
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/blobs/uploads/"):
		w.Header().Set("Location", r.URL.Path+"?_state=state-2")
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/blobs/uploads/"):
		w.Header().Set("Docker-Content-Digest", r.URL.Query().Get("digest"))
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/"):
		sum := sha256.Sum256(body)
		w.Header().Set("Docker-Content-Digest", "sha256:"+hex.EncodeToString(sum[:]))
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (o *originRecorder) all() []originRequest {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]originRequest(nil), o.requests...)
}

const integrationRouting = `
info_url: https://example.org/info
privacy_url: https://example.org/privacy
origin:
  registry: %s
  token_url: %s/token
  allowed_repository_prefix: "drycc/"
mirrors: {}
groups: {}
rules:
  - match: MATCH
    target: origin
`

// TestPushReachesOriginInOrder drives a complete push through the public
// handler and asserts every request arrived at the origin in order.
func TestPushReachesOriginInOrder(t *testing.T) {
	origin := &originRecorder{}
	originServer := httptest.NewServer(origin)
	defer originServer.Close()

	cfg, err := config.ParseRouting([]byte(fmt.Sprintf(integrationRouting, originServer.URL, originServer.URL)))
	if err != nil {
		t.Fatalf("configuration: %v", err)
	}
	defer func() { _ = cfg.Close() }()

	front := httptest.NewServer(httpapi.New(func() *config.Routing { return cfg },
		slog.New(slog.NewJSONHandler(io.Discard, nil))))
	defer front.Close()

	client := front.Client()
	auth := map[string]string{"Authorization": "Bearer test-token"}
	request := func(method, url string, body []byte) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, url, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range auth {
			req.Header.Set(k, v)
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp
	}

	// 1. Start the upload.
	resp := request(http.MethodPost, front.URL+"/v2/drycc/app/blobs/uploads/", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("upload create: %d", resp.StatusCode)
	}
	location := resp.Header.Get("Location")
	if !strings.HasPrefix(location, front.URL) {
		t.Fatalf("Location %q is not on this host", location)
	}

	// 2. Send the blob in two chunks, following the rotated Location each time.
	if resp := request(http.MethodPatch, location, []byte("hello ")); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first chunk: %d", resp.StatusCode)
	} else {
		location = resp.Header.Get("Location")
	}
	if resp := request(http.MethodPatch, location, []byte("world")); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("second chunk: %d", resp.StatusCode)
	} else {
		location = resp.Header.Get("Location")
	}

	// 3. Complete the blob with its digest.
	sum := sha256.Sum256([]byte("hello world"))
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if resp := request(http.MethodPut, location+"&digest="+digest, nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("blob commit: %d", resp.StatusCode)
	}

	// 4. Push the manifest under a tag.
	manifest := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`
	if resp := request(http.MethodPut, front.URL+"/v2/drycc/app/manifests/dev", []byte(manifest)); resp.StatusCode != http.StatusCreated {
		t.Fatalf("manifest put: %d", resp.StatusCode)
	}

	got := origin.all()
	want := []originRequest{
		{Method: http.MethodPost, Path: "/v2/drycc/app/blobs/uploads/"},
		{Method: http.MethodPatch, Path: "/v2/drycc/app/blobs/uploads/s1", RawQuery: "_state=state-1", Body: "hello "},
		{Method: http.MethodPatch, Path: "/v2/drycc/app/blobs/uploads/s1", RawQuery: "_state=state-2", Body: "world"},
		{Method: http.MethodPut, Path: "/v2/drycc/app/blobs/uploads/s1", RawQuery: "_state=state-2&digest=" + digest},
		{Method: http.MethodPut, Path: "/v2/drycc/app/manifests/dev", Body: manifest},
	}
	if len(got) != len(want) {
		t.Fatalf("origin received %d requests, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		g := got[i]
		if g.Method != w.Method || g.Path != w.Path {
			t.Errorf("request %d = %s %s, want %s %s", i, g.Method, g.Path, w.Method, w.Path)
		}
		if w.RawQuery != "" && g.RawQuery != w.RawQuery {
			t.Errorf("request %d query = %q, want %q", i, g.RawQuery, w.RawQuery)
		}
		if g.Body != w.Body {
			t.Errorf("request %d body = %q, want %q", i, g.Body, w.Body)
		}
		if g.Auth != "Bearer test-token" {
			t.Errorf("request %d lost the credential: %q", i, g.Auth)
		}
	}

	// 5. A repository outside the prefix is refused before any origin call.
	before := len(origin.all())
	if resp := request(http.MethodPost, front.URL+"/v2/other/app/blobs/uploads/", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("foreign repository: %d", resp.StatusCode)
	}
	if after := len(origin.all()); after != before {
		t.Errorf("foreign repository reached the origin %d times", after-before)
	}
}
