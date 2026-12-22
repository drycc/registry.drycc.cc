package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/drycc/signpost/internal/origin"
)

// BackupTag is one tag snapshot read from object storage.
type BackupTag struct {
	Repo      string
	Tag       string
	Digest    string
	MediaType string
	Updated   string
}

// Restore rebuilds a registry from the backup under the object-storage prefix.
type Restore struct {
	Targets  []*S3Writer
	Registry string
	Prefix   string
	Log      *slog.Logger
	DryRun   bool

	client *registryClient
}

// ListTags reads every tag snapshot from the first target that holds any.
func (r *Restore) ListTags(ctx context.Context) ([]BackupTag, error) {
	for _, target := range r.Targets {
		keys, err := target.List(ctx, target.KeyPrefix()+tagPrefix)
		if err != nil {
			continue
		}
		if len(keys) == 0 {
			continue
		}
		var tags []BackupTag
		for _, key := range keys {
			repo, tag, ok := parseTagKey(target.KeyPrefix(), key)
			if !ok || !strings.HasPrefix(repo, r.Prefix) {
				continue
			}
			body, _, err := readObject(ctx, target, key)
			if err != nil {
				return nil, err
			}
			var snapshot struct {
				Digest    string `json:"digest"`
				MediaType string `json:"mediaType"`
				Updated   string `json:"updated"`
			}
			if err := json.Unmarshal(body, &snapshot); err != nil {
				return nil, fmt.Errorf("tag snapshot %s: %w", key, err)
			}
			tags = append(tags, BackupTag{
				Repo: repo, Tag: tag, Digest: snapshot.Digest,
				MediaType: snapshot.MediaType, Updated: snapshot.Updated,
			})
		}
		sort.Slice(tags, func(i, j int) bool {
			if tags[i].Repo != tags[j].Repo {
				return tags[i].Repo < tags[j].Repo
			}
			return tags[i].Tag < tags[j].Tag
		})
		return tags, nil
	}
	return nil, fmt.Errorf("no tag snapshots found under %q", r.Prefix)
}

// Run restores every backed-up tag: blobs, then child manifests, then the
// manifest under its tag.
func (r *Restore) Run(ctx context.Context) error {
	tags, err := r.ListTags(ctx)
	if err != nil {
		return err
	}
	base, err := url.Parse(r.Registry)
	if err != nil {
		return err
	}
	r.client = &registryClient{base: base, http: &http.Client{Timeout: 10 * time.Minute}}

	for _, tag := range tags {
		if err := r.restoreTag(ctx, tag); err != nil {
			return fmt.Errorf("%s:%s: %w", tag.Repo, tag.Tag, err)
		}
	}
	return nil
}

func (r *Restore) restoreTag(ctx context.Context, tag BackupTag) error {
	reader := r.targetsWithData(ctx)
	if len(reader) == 0 {
		return fmt.Errorf("no target holds the backup")
	}
	order := []BackupManifest{}
	blobs := map[string]bool{}
	if err := r.collect(ctx, reader, tag.Repo, tag.Digest, &order, blobs, 0); err != nil {
		return err
	}

	for _, digest := range sortedKeys(blobs) {
		body, size, err := r.readBlob(ctx, reader, digest)
		if err != nil {
			return err
		}
		if r.DryRun {
			r.Log.Info("dry-run restore blob", "repo", tag.Repo, "digest", digest, "bytes", size)
			_ = body.Close()
			continue
		}
		err = r.client.UploadBlob(ctx, tag.Repo, digest, body, size)
		_ = body.Close()
		if err != nil {
			return err
		}
	}

	// order[1:] is already post-ordered (grandchildren before children), so it
	// is pushed forward: deepest manifest first, then the parent under its tag.
	for i := 1; i < len(order); i++ {
		manifest := order[i]
		if r.DryRun {
			r.Log.Info("dry-run restore manifest", "repo", tag.Repo, "digest", manifest.Digest)
			continue
		}
		if err := r.client.PutManifest(ctx, tag.Repo, manifest.Digest, manifest.MediaType, manifest.Body); err != nil {
			return err
		}
	}
	if r.DryRun {
		r.Log.Info("dry-run restore tag", "repo", tag.Repo, "tag", tag.Tag, "digest", tag.Digest)
		return nil
	}
	return r.client.PutManifest(ctx, tag.Repo, tag.Tag, tag.MediaType, order[0].Body)
}

type BackupManifest struct {
	Digest    string
	MediaType string
	Body      []byte
}

// collect walks a manifest and its children depth first, appending the manifest
// after its children and recording every blob digest.
func (r *Restore) collect(ctx context.Context, reader []*S3Writer, repo, digest string, order *[]BackupManifest, blobs map[string]bool, depth int) error {
	if depth > 4 {
		return fmt.Errorf("manifest nesting too deep at %s", digest)
	}
	body, mediaType, err := r.readManifest(ctx, reader, digest)
	if err != nil {
		return err
	}
	manifest, err := origin.ParseManifest(body)
	if err != nil {
		return err
	}
	if manifest.IsIndex() {
		for _, child := range manifest.Children() {
			if err := r.collect(ctx, reader, repo, child.Digest, order, blobs, depth+1); err != nil {
				return err
			}
		}
	} else {
		for _, blob := range manifest.Blobs() {
			blobs[blob.Digest] = true
		}
	}
	// The tagged manifest is appended last so order[0] is the top-level one.
	if depth == 0 {
		*order = append([]BackupManifest{{Digest: digest, MediaType: mediaType, Body: body}}, *order...)
	} else {
		*order = append(*order, BackupManifest{Digest: digest, MediaType: mediaType, Body: body})
	}
	return nil
}

// targetsWithData lists the targets in the order they should be read.
func (r *Restore) targetsWithData(context.Context) []*S3Writer {
	return r.Targets
}

func (r *Restore) readManifest(ctx context.Context, targets []*S3Writer, digest string) ([]byte, string, error) {
	for _, target := range targets {
		key, err := ManifestKey(target.KeyPrefix(), digest)
		if err != nil {
			return nil, "", err
		}
		body, _, err := readObject(ctx, target, key)
		if err != nil {
			continue
		}
		typeKey, _ := ManifestTypeKey(target.KeyPrefix(), digest)
		mediaType := ""
		if raw, _, err := readObject(ctx, target, typeKey); err == nil {
			mediaType = string(raw)
		}
		if mediaType == "" {
			mediaType = origin.MediaTypeOCIManifest
		}
		return body, mediaType, nil
	}
	return nil, "", fmt.Errorf("manifest %s not found in any target", digest)
}

func (r *Restore) readBlob(ctx context.Context, targets []*S3Writer, digest string) (io.ReadCloser, int64, error) {
	for _, target := range targets {
		key, err := BlobKey(target.KeyPrefix(), digest)
		if err != nil {
			return nil, 0, err
		}
		body, size, err := target.Get(ctx, key)
		if err != nil {
			continue
		}
		return body, size, nil
	}
	return nil, 0, fmt.Errorf("blob %s not found in any target", digest)
}

func readObject(ctx context.Context, target *S3Writer, key string) ([]byte, int64, error) {
	body, size, err := target.Get(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, 0, err
	}
	return data, size, nil
}

// parseTagKey inverts TagKey: <prefix>tags/<repo>/<tag>.json.
func parseTagKey(prefix, key string) (repo, tag string, ok bool) {
	rest, ok := strings.CutPrefix(key, prefix+tagPrefix)
	if !ok {
		return "", "", false
	}
	rest, ok = strings.CutSuffix(rest, ".json")
	if !ok {
		return "", "", false
	}
	i := strings.LastIndex(rest, "/")
	if i <= 0 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// registryClient pushes content into any OCI Distribution compliant registry.
type registryClient struct {
	base *url.URL
	http *http.Client
}

func (c *registryClient) UploadBlob(ctx context.Context, repo, digest string, body io.Reader, size int64) error {
	start := c.base.JoinPath("/v2/" + repo + "/blobs/uploads/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, start.String(), nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("start blob upload: %d", resp.StatusCode)
	}
	location := resp.Header.Get("Location")
	if location == "" {
		return fmt.Errorf("start blob upload: no Location")
	}
	put, err := c.base.Parse(location)
	if err != nil {
		return err
	}
	query := put.Query()
	query.Set("digest", digest)
	put.RawQuery = query.Encode()

	req, err = http.NewRequestWithContext(ctx, http.MethodPut, put.String(), body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err = c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("complete blob upload: %d", resp.StatusCode)
	}
	return nil
}

func (c *registryClient) PutManifest(ctx context.Context, repo, ref, mediaType string, body []byte) error {
	target := c.base.JoinPath("/v2/" + repo + "/manifests/" + ref)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target.String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mediaType)
	req.ContentLength = int64(len(body))
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("put manifest %s: %d", ref, resp.StatusCode)
	}
	return nil
}

// Digest reads the recorded digest of one backed-up tag.
func (r *Restore) Digest(ctx context.Context, repo, tag string) (string, error) {
	for _, target := range r.Targets {
		key := TagKey(target.KeyPrefix(), repo, tag)
		body, _, err := readObject(ctx, target, key)
		if err != nil {
			continue
		}
		var snapshot struct {
			Digest string `json:"digest"`
		}
		if err := json.Unmarshal(body, &snapshot); err != nil {
			return "", fmt.Errorf("tag snapshot %s: %w", key, err)
		}
		if snapshot.Digest == "" {
			return "", fmt.Errorf("tag snapshot %s has no digest", key)
		}
		return snapshot.Digest, nil
	}
	return "", fmt.Errorf("tag %s:%s not found in any target", repo, tag)
}
