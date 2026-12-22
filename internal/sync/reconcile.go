package sync

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/drycc/signpost/internal/origin"
)

// Reconciler scans the recent tags of every repository under the configured
// prefix and enqueues anything missing from any target.
type Reconciler struct {
	Worker     *Worker
	Prefixes   []string
	RecentTags int
	Interval   time.Duration
	Log        *slog.Logger
}

// Run reconciles on the configured interval until ctx is done.
func (r *Reconciler) Run(ctx context.Context) {
	interval := r.Interval
	if interval <= 0 {
		interval = time.Hour
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := r.ReconcileOnce(ctx); err != nil {
				r.Log.Warn("reconciliation pass failed", "error", err)
			}
		}
	}
}

// ReconcileOnce performs one pass.
func (r *Reconciler) ReconcileOnce(ctx context.Context) error {
	r.Worker.init()
	if r.Log == nil {
		r.Log = r.Worker.Log
	}
	repos, err := r.repositories(ctx)
	if err != nil {
		return err
	}
	recent := r.RecentTags
	if recent <= 0 {
		recent = 50
	}
	targets := r.Worker.TargetNames()
	for _, repo := range repos {
		if !underAnyPrefix(r.Prefixes, repo) {
			continue
		}
		if err := r.reconcileRepo(ctx, repo, recent, targets); err != nil {
			r.Log.Warn("reconciling repository failed", "repo", repo, "error", err)
		}
	}
	return nil
}

// underAnyPrefix reports whether repo starts with one of prefixes.
func underAnyPrefix(prefixes []string, repo string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(repo, prefix) {
			return true
		}
	}
	return false
}

// repositories prefers the origin catalog and falls back to the repositories
// recorded in the queue when the origin does not implement it.
func (r *Reconciler) repositories(ctx context.Context) ([]string, error) {
	token, err := r.Worker.Origin.TokenScope(ctx, "registry:catalog:*", r.Worker.Credential)
	if err == nil {
		if repos, catalogErr := r.Worker.Origin.Catalog(ctx, token); catalogErr == nil && len(repos) > 0 {
			return repos, nil
		}
	}
	repos, err := r.Worker.Queue.Repos(ctx)
	if err != nil {
		return nil, fmt.Errorf("list repositories: %w", err)
	}
	return repos, nil
}

func (r *Reconciler) reconcileRepo(ctx context.Context, repo string, recent int, targets []string) error {
	token, err := r.Worker.token(ctx, repo)
	if err != nil {
		return err
	}
	if err := r.Worker.limiter.Wait(ctx); err != nil {
		return err
	}
	tags, err := r.Worker.Origin.Tags(ctx, repo, token)
	if err != nil {
		return err
	}
	// The registry API exposes no creation time; the most recent tags are taken
	// as the lexicographically greatest names.
	sort.Sort(sort.Reverse(sort.StringSlice(tags)))
	if len(tags) > recent {
		tags = tags[:recent]
	}

	seen := map[string]bool{}
	for _, tag := range tags {
		if err := r.Worker.limiter.Wait(ctx); err != nil {
			return err
		}
		body, _, digest, err := r.Worker.Origin.FetchManifest(ctx, repo, tag, token)
		if err != nil {
			r.Log.Warn("reconciling tag failed", "repo", repo, "tag", tag, "error", err)
			continue
		}
		if digest == "" {
			continue
		}
		manifest, err := origin.ParseManifest(body)
		if err != nil {
			r.Log.Warn("parsing manifest failed", "repo", repo, "tag", tag, "error", err)
			continue
		}
		if err := r.Worker.Queue.EnqueueAllJobs(ctx, Job{
			Kind: KindManifest, Digest: digest, Repo: repo, Tag: tag,
		}, targets, PriorityLow); err != nil {
			return err
		}
		manifests := []*origin.Manifest{manifest}
		if manifest.IsIndex() {
			for _, child := range manifest.Children() {
				if seen[child.Digest] {
					continue
				}
				seen[child.Digest] = true
				if err := r.Worker.Queue.EnqueueAllJobs(ctx, Job{
					Kind: KindManifest, Digest: child.Digest, Repo: repo,
				}, targets, PriorityLow); err != nil {
					return err
				}
				childBody, _, _, err := r.Worker.Origin.FetchManifest(ctx, repo, child.Digest, token)
				if err != nil {
					r.Log.Warn("resolving index child failed", "repo", repo, "digest", child.Digest, "error", err)
					continue
				}
				childManifest, err := origin.ParseManifest(childBody)
				if err != nil {
					continue
				}
				manifests = append(manifests, childManifest)
			}
		}
		for _, m := range manifests {
			for _, blob := range m.Blobs() {
				if err := r.enqueueMissing(ctx, repo, blob.Digest, targets); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// enqueueMissing enqueues a blob only for targets that do not hold it yet.
func (r *Reconciler) enqueueMissing(ctx context.Context, repo, digest string, targets []string) error {
	for _, targetName := range targets {
		target, ok := r.Worker.Targets[targetName]
		if !ok {
			continue
		}
		key, err := BlobKey(target.KeyPrefix(), digest)
		if err != nil {
			return err
		}
		exists, err := target.Exists(ctx, key)
		if err != nil {
			return err
		}
		if exists {
			r.Worker.warm(targetName, digest)
			continue
		}
		if err := r.Worker.Queue.Enqueue(ctx, digest, repo, targetName, PriorityLow); err != nil {
			return err
		}
	}
	return nil
}
