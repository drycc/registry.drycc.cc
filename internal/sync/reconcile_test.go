package sync

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/drycc/signpost/internal/config"
	"github.com/drycc/signpost/internal/origin"
)

// originWithCatalog points the worker at a fresh fake origin that serves the
// catalog and tag lists.
func originWithCatalog(f *workerFixture, repos []string, tags map[string][]string) *origin.Client {
	f.origin.repos = repos
	f.origin.tags = tags
	server := httptest.NewServer(f.origin)
	return origin.New(func() config.Origin {
		return config.Origin{Registry: server.URL, TokenURL: server.URL + "/token", AllowedRepositoryPrefixes: []string{"drycc/"}}
	}, server.Client())
}

func TestReconcileEnqueuesOnlyMissingPairs(t *testing.T) {
	f := newWorkerFixture(t)
	ctx := context.Background()
	f.worker.Origin = originWithCatalog(f, []string{"drycc/app", "other/app"}, map[string][]string{
		"drycc/app": {"v1", "v2"},
	})
	f.worker.Targets["t1"].prefix = "registry/"

	const configDigest = "sha256:" + "4444444444444444444444444444444444444444444444444444444444444444"
	imageManifest := func(tag string) []byte {
		return []byte(fmt.Sprintf(`{
		  "schemaVersion": 2,
		  "mediaType": "application/vnd.oci.image.manifest.v1+json",
		  "config": {"mediaType": "application/vnd.oci.image.config.v1+json", "digest": %q, "size": 1},
		  "layers": [{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": %q, "size": 2}]
		}`, configDigest, layerDigest))
	}
	f.origin.manifests["v1"] = imageManifest("v1")
	f.origin.manifests["v2"] = imageManifest("v2")
	f.origin.manifests[testManifestDigest] = imageManifest("v1")
	f.origin.types["v1"] = "application/vnd.oci.image.manifest.v1+json"
	f.origin.types["v2"] = "application/vnd.oci.image.manifest.v1+json"
	f.origin.digests["v1"] = testManifestDigest
	f.origin.digests["v2"] = testManifestDigest

	// The layer is already in the bucket; the config blob is not.
	f.s3.objects["/b/registry/sha256/"+strings.TrimPrefix(layerDigest, "sha256:")] = []byte("present")

	reconciler := &Reconciler{
		Worker:     f.worker,
		Prefixes:   []string{"drycc/"},
		RecentTags: 50,
		Log:        f.worker.Log,
	}
	if err := reconciler.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}

	// The present blob is not queued, the missing config blob is.
	if rows, _ := f.queue.Status(ctx, layerDigest); len(rows) != 0 {
		t.Errorf("present blob was enqueued: %+v", rows)
	}
	rows, err := f.queue.Status(ctx, configDigest)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Kind != KindBlob || rows[0].Target != "t1" {
		t.Errorf("missing blob jobs = %+v", rows)
	}
	// The manifest job carries the tag.
	jobs, err := f.queue.Claim(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	foundTagged := false
	for _, job := range jobs {
		if job.Kind == KindManifest && job.Tag == "v2" {
			foundTagged = true
		}
		if job.Repo != "drycc/app" {
			t.Errorf("foreign repository enqueued: %+v", job)
		}
	}
	if !foundTagged {
		t.Errorf("no tagged manifest job enqueued: %+v", jobs)
	}
}

func TestUnderAnyPrefix(t *testing.T) {
	prefixes := []string{"drycc/", "drycc-addons/"}
	for _, tc := range []struct {
		repo string
		want bool
	}{
		{"drycc/controller", true},
		{"drycc-addons/addons", true},
		{"other/controller", false},
		{"drycc-addons", false},
	} {
		if got := underAnyPrefix(prefixes, tc.repo); got != tc.want {
			t.Errorf("underAnyPrefix(%q) = %v, want %v", tc.repo, got, tc.want)
		}
	}
}
