package sync

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type registryCall struct {
	Method string
	Path   string
	Query  string
	Body   string
	Type   string
}

type fakeRegistry struct {
	mu    sync.Mutex
	calls []registryCall
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, registryCall{
		Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
		Body: string(body), Type: r.Header.Get("Content-Type"),
	})
	f.mu.Unlock()

	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/"):
		w.Header().Set("Location", r.URL.Path+"u1")
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/blobs/uploads/"):
		w.Header().Set("Docker-Content-Digest", r.URL.Query().Get("digest"))
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/"):
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeRegistry) all() []registryCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]registryCall(nil), f.calls...)
}

func newRestoreFixture(t *testing.T) (*fakeS3, *fakeRegistry, *Restore) {
	t.Helper()
	fake, writer := newFakeS3(t)
	registry := &fakeRegistry{}
	server := httptest.NewServer(registry)
	t.Cleanup(server.Close)
	return fake, registry, &Restore{
		Targets:  []*S3Writer{writer},
		Registry: server.URL,
		Prefix:   "drycc/",
		Log:      slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}
}

const (
	configDigest   = "sha256:" + "4444444444444444444444444444444444444444444444444444444444444444"
	childManDigest = "sha256:" + "5555555555555555555555555555555555555555555555555555555555555555"
	innerDigest    = "sha256:" + "6666666666666666666666666666666666666666666666666666666666666666"
)

func imageManifestJSON() []byte {
	return []byte(fmt.Sprintf(`{
	  "schemaVersion": 2,
	  "mediaType": "application/vnd.oci.image.manifest.v1+json",
	  "config": {"mediaType": "application/vnd.oci.image.config.v1+json", "digest": %q, "size": 1},
	  "layers": [{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": %q, "size": 2}]
	}`, configDigest, layerDigest))
}

// seedBackup writes one tagged image manifest into the fake bucket.
func seedBackup(t *testing.T, fake *fakeS3, digest string, manifest []byte) {
	t.Helper()
	hexPart := strings.TrimPrefix(digest, "sha256:")
	fake.objects["/b/registry/manifests/sha256/"+hexPart] = manifest
	fake.objects["/b/registry/manifests/sha256/"+hexPart+".type"] = []byte("application/vnd.oci.image.manifest.v1+json")
	fake.objects["/b/registry/tags/drycc/app/v1.json"] = []byte(fmt.Sprintf(
		`{"digest":%q,"mediaType":"application/vnd.oci.image.manifest.v1+json","updated":"2024-01-01T00:00:00Z"}`, digest))
	fake.objects["/b/registry/sha256/"+strings.TrimPrefix(configDigest, "sha256:")] = []byte("config")
	fake.objects["/b/registry/sha256/"+strings.TrimPrefix(layerDigest, "sha256:")] = []byte("layer")
}

func TestRestorePushesBlobsBeforeManifests(t *testing.T) {
	fake, registry, restore := newRestoreFixture(t)
	manifest := imageManifestJSON()
	seedBackup(t, fake, testManifestDigest, manifest)

	if err := restore.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := registry.all()
	var blobPuts, manifestPuts int
	firstManifest := -1
	lastBlob := -1
	for i, call := range calls {
		switch {
		case call.Method == http.MethodPut && strings.Contains(call.Path, "/blobs/uploads/"):
			blobPuts++
			lastBlob = i
			if !strings.Contains(call.Query, "digest=sha256") {
				t.Errorf("blob upload without digest: %+v", call)
			}
		case call.Method == http.MethodPut && strings.Contains(call.Path, "/manifests/"):
			manifestPuts++
			if firstManifest < 0 {
				firstManifest = i
			}
			if call.Body != string(manifest) {
				t.Errorf("manifest bytes changed in transit")
			}
			if call.Type != "application/vnd.oci.image.manifest.v1+json" {
				t.Errorf("manifest Content-Type = %q", call.Type)
			}
			if !strings.HasSuffix(call.Path, "/manifests/v1") {
				t.Errorf("manifest path = %q, want the tag", call.Path)
			}
		}
	}
	if blobPuts != 2 {
		t.Errorf("blob uploads = %d, want 2 (config and layer)", blobPuts)
	}
	if manifestPuts != 1 {
		t.Errorf("manifest writes = %d, want 1", manifestPuts)
	}
	if firstManifest < lastBlob {
		t.Errorf("manifest written before its blobs: %+v", calls)
	}
}

func TestRestorePushesIndexChildrenFirst(t *testing.T) {
	fake, registry, restore := newRestoreFixture(t)
	child := imageManifestJSON()
	index := []byte(fmt.Sprintf(`{
	  "schemaVersion": 2,
	  "mediaType": "application/vnd.oci.image.index.v1+json",
	  "manifests": [{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": %q, "size": %d}]
	}`, childManDigest, len(child)))

	seedBackup(t, fake, testManifestDigest, index)
	fake.objects["/b/registry/manifests/sha256/"+strings.TrimPrefix(childManDigest, "sha256:")] = child
	fake.objects["/b/registry/manifests/sha256/"+strings.TrimPrefix(childManDigest, "sha256:")+".type"] = []byte("application/vnd.oci.image.manifest.v1+json")

	if err := restore.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, call := range registry.all() {
		if call.Method == http.MethodPut && strings.Contains(call.Path, "/manifests/") {
			order = append(order, call.Path[strings.LastIndex(call.Path, "/")+1:])
		}
	}
	if len(order) != 2 {
		t.Fatalf("manifest writes = %v, want the child then the tag", order)
	}
	if order[0] != childManDigest || order[1] != "v1" {
		t.Fatalf("manifest order = %v, want child by digest then v1", order)
	}
}

func TestRestoreNestedIndexChildrenBeforeParents(t *testing.T) {
	fake, registry, restore := newRestoreFixture(t)
	image := imageManifestJSON()
	inner := []byte(fmt.Sprintf(`{
	  "schemaVersion": 2,
	  "mediaType": "application/vnd.oci.image.index.v1+json",
	  "manifests": [{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": %q, "size": %d}]
	}`, childManDigest, len(image)))
	top := []byte(fmt.Sprintf(`{
	  "schemaVersion": 2,
	  "mediaType": "application/vnd.oci.image.index.v1+json",
	  "manifests": [{"mediaType": "application/vnd.oci.image.index.v1+json", "digest": %q, "size": %d}]
	}`, innerDigest, len(inner)))

	seedBackup(t, fake, testManifestDigest, top)
	for digest, body := range map[string][]byte{innerDigest: inner, childManDigest: image} {
		fake.objects["/b/registry/manifests/sha256/"+strings.TrimPrefix(digest, "sha256:")] = body
		fake.objects["/b/registry/manifests/sha256/"+strings.TrimPrefix(digest, "sha256:")+".type"] = []byte("application/vnd.oci.image.index.v1+json")
	}

	if err := restore.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, call := range registry.all() {
		if call.Method == http.MethodPut && strings.Contains(call.Path, "/manifests/") {
			order = append(order, call.Path[strings.LastIndex(call.Path, "/")+1:])
		}
	}
	want := []string{childManDigest, innerDigest, "v1"}
	if len(order) != len(want) {
		t.Fatalf("manifest order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("manifest order = %v, want %v", order, want)
		}
	}
}

func TestRestoreDryRunWritesNothing(t *testing.T) {
	fake, registry, restore := newRestoreFixture(t)
	seedBackup(t, fake, testManifestDigest, imageManifestJSON())
	restore.DryRun = true
	if err := restore.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls := registry.all(); len(calls) != 0 {
		t.Fatalf("dry run wrote to the registry: %+v", calls)
	}
}

func TestBackupDigestAndListing(t *testing.T) {
	fake, _, restore := newRestoreFixture(t)
	seedBackup(t, fake, testManifestDigest, imageManifestJSON())

	tags, err := restore.ListTags(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != 1 || tags[0].Repo != "drycc/app" || tags[0].Tag != "v1" || tags[0].Digest != testManifestDigest {
		t.Fatalf("tags = %+v", tags)
	}
	digest, err := restore.Digest(context.Background(), "drycc/app", "v1")
	if err != nil {
		t.Fatal(err)
	}
	if digest != testManifestDigest {
		t.Errorf("digest = %q", digest)
	}
}
