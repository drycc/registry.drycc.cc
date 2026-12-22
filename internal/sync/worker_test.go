package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drycc/signpost/internal/config"
	"github.com/drycc/signpost/internal/origin"
	"github.com/drycc/signpost/internal/probe"
)

const (
	testManifestDigest = "sha256:" + "1111111111111111111111111111111111111111111111111111111111111111"
	layerDigest        = "sha256:" + "2222222222222222222222222222222222222222222222222222222222222222"
	childDigest        = "sha256:" + "3333333333333333333333333333333333333333333333333333333333333333"
)

type fakeOrigin struct {
	blobs     map[string][]byte
	manifests map[string][]byte
	types     map[string]string
	digests   map[string]string
	repos     []string
	tags      map[string][]string
}

func (f *fakeOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/v2/_catalog":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"repositories": f.repos})
	case strings.HasSuffix(r.URL.Path, "/tags/list"):
		repo := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v2/"), "/tags/list")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"name": repo, "tags": f.tags[repo]})
	case r.URL.Path == "/token":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"pull-token"}`))
	case strings.Contains(r.URL.Path, "/blobs/"):
		digest := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		body, ok := f.blobs[digest]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	case strings.Contains(r.URL.Path, "/manifests/"):
		ref := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		body, ok := f.manifests[ref]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", f.types[ref])
		w.Header().Set("Docker-Content-Digest", f.digests[ref])
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type workerFixture struct {
	worker *Worker
	queue  *Queue
	s3     *fakeS3
	origin *fakeOrigin
}

func newWorkerFixture(t *testing.T) *workerFixture {
	t.Helper()
	q, err := OpenQueue(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = q.Close() })

	originData := &fakeOrigin{
		blobs:     map[string][]byte{},
		manifests: map[string][]byte{},
		types:     map[string]string{},
		digests:   map[string]string{},
	}
	server := httptest.NewServer(originData)
	t.Cleanup(server.Close)

	fake, writer := newFakeS3(t)
	originClient := origin.New(func() config.Origin {
		return config.Origin{
			Registry:                  server.URL,
			TokenURL:                  server.URL + "/token",
			AllowedRepositoryPrefixes: []string{"drycc/"},
		}
	}, server.Client())

	now := time.Unix(1700000000, 0)
	worker := &Worker{
		Queue:   q,
		Targets: map[string]*S3Writer{"t1": writer},
		Origin:  originClient,
		Probes: probe.New(probe.Config{
			TTLMissing: time.Minute, MaxMissing: 10, Threshold: 5, Cooldown: time.Second,
			Now: func() time.Time { return now },
		}),
		Log:               slog.New(slog.NewJSONHandler(io.Discard, nil)),
		UploadConcurrency: 1,
		OriginQPS:         1000,
		Now:               func() time.Time { return now },
	}
	return &workerFixture{worker: worker, queue: q, s3: fake, origin: originData}
}

func (f *workerFixture) claimOne(t *testing.T) Job {
	t.Helper()
	jobs, err := f.queue.Claim(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 {
		t.Fatalf("claimed %d jobs, want 1", len(jobs))
	}
	return jobs[0]
}

func TestWorkerCopiesBlob(t *testing.T) {
	f := newWorkerFixture(t)
	ctx := context.Background()
	payload := []byte("layer bytes")
	f.origin.blobs[layerDigest] = payload

	if err := f.queue.Enqueue(ctx, layerDigest, "drycc/app", "t1", PriorityNormal); err != nil {
		t.Fatal(err)
	}
	job := f.claimOne(t)
	if err := f.worker.Process(ctx, job); err != nil {
		t.Fatalf("process: %v", err)
	}
	if err := f.queue.Complete(ctx, job); err != nil {
		t.Fatal(err)
	}

	key := "/b/registry/sha256/" + strings.TrimPrefix(layerDigest, "sha256:")
	if !strings.HasPrefix(string(f.s3.objects[key]), "layer bytes") {
		t.Fatalf("object %s = %q", key, f.s3.objects[key])
	}
	if got, ok := f.worker.Probes.Lookup("t1", layerDigest); !ok || got != probe.Present {
		t.Errorf("probe cache not warmed: %v %v", got, ok)
	}
	rows, err := f.queue.Status(ctx, layerDigest)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].Status != StatusDone {
		t.Errorf("status = %q, want done", rows[0].Status)
	}
}

func TestWorkerSkipsPresentBlob(t *testing.T) {
	f := newWorkerFixture(t)
	ctx := context.Background()
	// Pre-populate the bucket so the worker does not have to fetch.
	key := "registry/sha256/" + strings.TrimPrefix(layerDigest, "sha256:")
	f.s3.objects["/b/"+key] = []byte("already here")
	f.origin.blobs[layerDigest] = []byte("origin bytes")

	if err := f.queue.Enqueue(ctx, layerDigest, "drycc/app", "t1", PriorityNormal); err != nil {
		t.Fatal(err)
	}
	job := f.claimOne(t)
	if err := f.worker.Process(ctx, job); err != nil {
		t.Fatalf("process: %v", err)
	}
	if got := string(f.s3.objects["/b/"+key]); got != "already here" {
		t.Errorf("object was rewritten: %q", got)
	}
	if got, ok := f.worker.Probes.Lookup("t1", layerDigest); !ok || got != probe.Present {
		t.Errorf("probe cache not warmed for a present object")
	}
}

func TestWorkerDryRunWritesNothing(t *testing.T) {
	f := newWorkerFixture(t)
	ctx := context.Background()
	f.origin.blobs[layerDigest] = []byte("bytes")
	f.worker.DryRun = true
	if err := f.queue.Enqueue(ctx, layerDigest, "drycc/app", "t1", PriorityNormal); err != nil {
		t.Fatal(err)
	}
	job := f.claimOne(t)
	if err := f.worker.Process(ctx, job); err != nil {
		t.Fatalf("process: %v", err)
	}
	if len(f.s3.all()) != 0 {
		t.Errorf("dry run wrote %d objects", len(f.s3.all()))
	}
}

func TestWorkerWritesManifestAndTagSnapshot(t *testing.T) {
	f := newWorkerFixture(t)
	ctx := context.Background()
	manifest := fmt.Sprintf(`{
	  "schemaVersion": 2,
	  "mediaType": "application/vnd.oci.image.manifest.v1+json",
	  "config": {"mediaType": "application/vnd.oci.image.config.v1+json", "digest": %q, "size": 1},
	  "layers": [{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": %q, "size": 2}]
	}`, testManifestDigest, layerDigest)
	f.origin.manifests[testManifestDigest] = []byte(manifest)
	f.origin.types[testManifestDigest] = origin.MediaTypeOCIManifest
	f.origin.digests[testManifestDigest] = testManifestDigest

	if err := f.queue.EnqueueJob(ctx, Job{
		Kind: KindManifest, Digest: testManifestDigest, Repo: "drycc/app", Target: "t1", Tag: "v1",
	}, PriorityNormal); err != nil {
		t.Fatal(err)
	}
	job := f.claimOne(t)
	if err := f.worker.Process(ctx, job); err != nil {
		t.Fatalf("process: %v", err)
	}
	hexPart := strings.TrimPrefix(testManifestDigest, "sha256:")
	for _, key := range []string{
		"/b/registry/manifests/sha256/" + hexPart,
		"/b/registry/manifests/sha256/" + hexPart + ".type",
		"/b/registry/tags/drycc/app/v1.json",
	} {
		if _, ok := f.s3.objects[key]; !ok {
			t.Errorf("missing object %s", key)
		}
	}
	var snapshot struct {
		Digest    string `json:"digest"`
		MediaType string `json:"mediaType"`
		Updated   string `json:"updated"`
	}
	if err := json.Unmarshal(f.s3.objects["/b/registry/tags/drycc/app/v1.json"], &snapshot); err != nil {
		t.Fatalf("tag snapshot: %v", err)
	}
	if snapshot.Digest != testManifestDigest || snapshot.MediaType != origin.MediaTypeOCIManifest || snapshot.Updated == "" {
		t.Errorf("tag snapshot = %+v", snapshot)
	}

	// Every blob of the manifest is queued for the target.
	rows, err := f.queue.Status(ctx, layerDigest)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Target != "t1" || rows[0].Kind != KindBlob {
		t.Errorf("blob jobs = %+v", rows)
	}
}

func TestWorkerResolvesIndexChildren(t *testing.T) {
	f := newWorkerFixture(t)
	ctx := context.Background()
	index := fmt.Sprintf(`{
	  "schemaVersion": 2,
	  "mediaType": "application/vnd.oci.image.index.v1+json",
	  "manifests": [{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": %q, "size": 5}]
	}`, childDigest)
	f.origin.manifests[testManifestDigest] = []byte(index)
	f.origin.types[testManifestDigest] = origin.MediaTypeOCIIndex
	f.origin.digests[testManifestDigest] = testManifestDigest

	if err := f.queue.EnqueueJob(ctx, Job{
		Kind: KindManifest, Digest: testManifestDigest, Repo: "drycc/app", Target: "t1",
	}, PriorityNormal); err != nil {
		t.Fatal(err)
	}
	job := f.claimOne(t)
	if err := f.worker.Process(ctx, job); err != nil {
		t.Fatalf("process: %v", err)
	}
	rows, err := f.queue.Status(ctx, childDigest)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Kind != KindManifest {
		t.Fatalf("child manifest jobs = %+v", rows)
	}
}

func TestRateLimiterSpacesRequests(t *testing.T) {
	limiter := newRateLimiter(100, 1)
	ctx := context.Background()
	start := time.Now()
	for i := 0; i < 11; i++ {
		if err := limiter.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	elapsed := time.Since(start)
	if elapsed < 90*time.Millisecond {
		t.Fatalf("11 requests with burst 1 at 100/s took %v, want at least 90ms", elapsed)
	}
}

func TestTargetNamesAreStable(t *testing.T) {
	f := newWorkerFixture(t)
	f.worker.Targets["t0"] = nil
	got := f.worker.TargetNames()
	if len(got) != 2 || got[0] != "t0" || got[1] != "t1" {
		t.Fatalf("TargetNames = %v", got)
	}
}

func TestWorkerRefreshesTokenOn401(t *testing.T) {
	f := newWorkerFixture(t)
	ctx := context.Background()
	f.origin.blobs[layerDigest] = []byte("bytes")

	// The origin issues a token that is immediately stale, then a good one.
	var tokenCalls, blobCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			n := tokenCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"token":"token-%d","expires_in":300}`, n)
		case strings.Contains(r.URL.Path, "/blobs/"):
			if blobCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", fmt.Sprint(len(f.origin.blobs[layerDigest])))
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(f.origin.blobs[layerDigest])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	f.worker.Origin = origin.New(func() config.Origin {
		return config.Origin{Registry: server.URL, TokenURL: server.URL + "/token", AllowedRepositoryPrefixes: []string{"drycc/"}}
	}, server.Client())

	if err := f.queue.Enqueue(ctx, layerDigest, "drycc/app", "t1", PriorityNormal); err != nil {
		t.Fatal(err)
	}
	job := f.claimOne(t)
	if err := f.worker.Process(ctx, job); err != nil {
		t.Fatalf("process: %v", err)
	}
	if tokenCalls.Load() != 2 {
		t.Errorf("token requests = %d, want 2 (one refresh after 401)", tokenCalls.Load())
	}
}

func TestDryRunLeavesQueueRowRunning(t *testing.T) {
	f := newWorkerFixture(t)
	ctx := context.Background()
	f.worker.DryRun = true
	if err := f.queue.Enqueue(ctx, layerDigest, "drycc/app", "t1", PriorityNormal); err != nil {
		t.Fatal(err)
	}
	job := f.claimOne(t)
	f.worker.handle(ctx, job)

	rows, err := f.queue.Status(ctx, layerDigest)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].Status != StatusRunning {
		t.Fatalf("status after dry run = %q, want running so the next start releases it", rows[0].Status)
	}
	if err := f.queue.RequeueRunning(ctx); err != nil {
		t.Fatal(err)
	}
	if jobs, _ := f.queue.Claim(ctx, 1); len(jobs) != 1 {
		t.Fatal("job lost after a dry run")
	}
}
