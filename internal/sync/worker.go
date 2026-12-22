package sync

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/drycc/signpost/internal/obs"
	"github.com/drycc/signpost/internal/origin"
	"github.com/drycc/signpost/internal/probe"
)

// Worker copies queued blobs and manifests from the origin to the targets.
type Worker struct {
	Queue      *Queue
	Targets    map[string]*S3Writer
	Origin     *origin.Client
	Credential *origin.Credential
	Probes     *probe.Cache
	Metrics    *obs.Metrics
	Log        *slog.Logger
	DryRun     bool

	UploadConcurrency int
	OriginQPS         int
	Now               func() time.Time

	once    sync.Once
	limiter *rateLimiter

	mu     sync.Mutex
	tokens map[string]tokenEntry
}

type tokenEntry struct {
	token  string
	expiry time.Time
}

func (w *Worker) init() {
	w.once.Do(func() {
		if w.Log == nil {
			w.Log = slog.Default()
		}
		if w.Now == nil {
			w.Now = time.Now
		}
		if w.UploadConcurrency <= 0 {
			w.UploadConcurrency = 4
		}
		if w.OriginQPS <= 0 {
			w.OriginQPS = 80
		}
		w.limiter = newRateLimiter(float64(w.OriginQPS), float64(w.OriginQPS))
		w.tokens = make(map[string]tokenEntry)
	})
}

// TargetNames returns the configured targets in a stable order.
func (w *Worker) TargetNames() []string {
	names := make([]string, 0, len(w.Targets))
	for name := range w.Targets {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Run claims and processes jobs until ctx is done.
func (w *Worker) Run(ctx context.Context) {
	w.init()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		jobs, err := w.Queue.Claim(ctx, w.UploadConcurrency)
		if err != nil {
			w.Log.Error("claiming sync jobs failed", "error", err)
			if !sleepCtx(ctx, ticker) {
				return
			}
			continue
		}
		if len(jobs) == 0 {
			if !sleepCtx(ctx, ticker) {
				return
			}
			continue
		}
		var wg sync.WaitGroup
		for _, job := range jobs {
			wg.Add(1)
			go func(job Job) {
				defer wg.Done()
				w.handle(ctx, job)
			}(job)
		}
		wg.Wait()
		w.recordDepth(ctx)
	}
}

func sleepCtx(ctx context.Context, ticker *time.Ticker) bool {
	select {
	case <-ctx.Done():
		return false
	case <-ticker.C:
		return true
	}
}

func (w *Worker) recordDepth(ctx context.Context) {
	if w.Metrics == nil {
		return
	}
	counts, err := w.Queue.Counts(ctx)
	if err != nil {
		return
	}
	for status, n := range counts {
		w.Metrics.QueueDepth.WithLabelValues(status).Set(float64(n))
	}
}

func (w *Worker) handle(ctx context.Context, job Job) {
	if err := w.Process(ctx, job); err != nil {
		w.Log.Warn("sync job failed",
			"kind", job.Kind, "digest", job.Digest, "repo", job.Repo, "target", job.Target,
			"attempt", job.Attempts+1, "error", err)
		if failErr := w.Queue.Fail(ctx, job, err); failErr != nil {
			w.Log.Error("recording sync failure failed", "error", failErr)
		}
		return
	}
	if err := w.Queue.Complete(ctx, job); err != nil {
		w.Log.Error("completing sync job failed", "digest", job.Digest, "target", job.Target, "error", err)
	}
}

// Process executes one job without touching its queue row.
func (w *Worker) Process(ctx context.Context, job Job) error {
	w.init()
	target, ok := w.Targets[job.Target]
	if !ok {
		return fmt.Errorf("unknown target %q", job.Target)
	}
	switch job.Kind {
	case KindManifest:
		return w.processManifest(ctx, target, job)
	case KindBlob, "":
		return w.processBlob(ctx, target, job)
	default:
		return fmt.Errorf("unknown job kind %q", job.Kind)
	}
}

func (w *Worker) processBlob(ctx context.Context, target *S3Writer, job Job) error {
	key, err := BlobKey(target.KeyPrefix(), job.Digest)
	if err != nil {
		return err
	}
	if w.DryRun {
		w.Log.Info("dry-run", "kind", KindBlob, "target", job.Target, "key", key, "digest", job.Digest)
		return nil
	}
	if exists, err := target.Exists(ctx, key); err == nil && exists {
		w.warm(job.Target, job.Digest)
		return nil
	}
	token, err := w.token(ctx, job.Repo)
	if err != nil {
		return err
	}
	if err := w.limiter.Wait(ctx); err != nil {
		return err
	}
	size, err := w.Origin.BlobSize(ctx, job.Repo, job.Digest, token)
	if err != nil {
		return err
	}
	if err := w.limiter.Wait(ctx); err != nil {
		return err
	}
	body, streamSize, err := w.Origin.FetchBlob(ctx, job.Repo, job.Digest, token)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	if streamSize >= 0 {
		size = streamSize
	}
	started := w.Now()
	if err := target.Put(ctx, key, body, size, "application/octet-stream"); err != nil {
		return err
	}
	if w.Metrics != nil {
		w.Metrics.SyncBytes.WithLabelValues(job.Target).Add(float64(size))
		w.Metrics.SyncDuration.WithLabelValues(job.Target).Observe(w.Now().Sub(started).Seconds())
	}
	w.warm(job.Target, job.Digest)
	w.Log.Info("blob synced", "target", job.Target, "repo", job.Repo, "digest", job.Digest, "bytes", size)
	return nil
}

func (w *Worker) processManifest(ctx context.Context, target *S3Writer, job Job) error {
	prefix := target.KeyPrefix()
	key, err := ManifestKey(prefix, job.Digest)
	if err != nil {
		return err
	}
	typeKey, err := ManifestTypeKey(prefix, job.Digest)
	if err != nil {
		return err
	}
	if w.DryRun {
		w.Log.Info("dry-run", "kind", KindManifest, "target", job.Target, "key", key, "digest", job.Digest, "tag", job.Tag)
		return nil
	}
	token, err := w.token(ctx, job.Repo)
	if err != nil {
		return err
	}
	if err := w.limiter.Wait(ctx); err != nil {
		return err
	}
	body, mediaType, gotDigest, err := w.Origin.FetchManifest(ctx, job.Repo, job.Digest, token)
	if err != nil {
		return err
	}
	if gotDigest != "" && gotDigest != job.Digest {
		return fmt.Errorf("origin returned manifest %s for %s", gotDigest, job.Digest)
	}
	if mediaType == "" {
		mediaType = origin.MediaTypeOCIManifest
	}
	if err := target.Put(ctx, key, bytes.NewReader(body), int64(len(body)), mediaType); err != nil {
		return err
	}
	if err := target.Put(ctx, typeKey, strings.NewReader(mediaType), int64(len(mediaType)), "text/plain; charset=utf-8"); err != nil {
		return err
	}
	if job.Tag != "" {
		snapshot := fmt.Sprintf(`{"digest":%q,"mediaType":%q,"updated":%q}`,
			job.Digest, mediaType, w.Now().UTC().Format(time.RFC3339))
		tagKey := TagKey(prefix, job.Repo, job.Tag)
		if err := target.Put(ctx, tagKey, strings.NewReader(snapshot), int64(len(snapshot)), "application/json"); err != nil {
			return err
		}
	}

	manifest, err := origin.ParseManifest(body)
	if err != nil {
		return err
	}
	if manifest.IsIndex() {
		for _, child := range manifest.Children() {
			if err := w.Queue.EnqueueAllJobs(ctx, Job{
				Kind: KindManifest, Digest: child.Digest, Repo: job.Repo,
			}, w.TargetNames(), PriorityNormal); err != nil {
				return err
			}
		}
		return nil
	}
	for _, blob := range manifest.Blobs() {
		if err := w.Queue.EnqueueAll(ctx, blob.Digest, job.Repo, w.TargetNames(), PriorityNormal); err != nil {
			return err
		}
	}
	return nil
}

func (w *Worker) warm(target, digest string) {
	if w.Probes != nil {
		w.Probes.Warm(target, digest)
	}
}

// token returns a cached pull token for a repository.
func (w *Worker) token(ctx context.Context, repo string) (string, error) {
	w.mu.Lock()
	entry, ok := w.tokens[repo]
	w.mu.Unlock()
	if ok && w.Now().Before(entry.expiry) {
		return entry.token, nil
	}
	if err := w.limiter.Wait(ctx); err != nil {
		return "", err
	}
	token, err := w.Origin.Token(ctx, repo, w.Credential)
	if err != nil {
		return "", err
	}
	w.mu.Lock()
	w.tokens[repo] = tokenEntry{token: token, expiry: w.Now().Add(5 * time.Minute)}
	w.mu.Unlock()
	return token, nil
}

// rateLimiter spaces requests at a fixed rate with a bounded burst.
type rateLimiter struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func newRateLimiter(rate, burst float64) *rateLimiter {
	return &rateLimiter{rate: rate, burst: burst, tokens: burst, last: time.Now()}
}

// Wait blocks until a token is available or ctx is done.
func (l *rateLimiter) Wait(ctx context.Context) error {
	for {
		l.mu.Lock()
		now := time.Now()
		elapsed := now.Sub(l.last).Seconds()
		if elapsed > 0 {
			l.tokens += elapsed * l.rate
			if l.tokens > l.burst {
				l.tokens = l.burst
			}
			l.last = now
		}
		if l.tokens >= 1 {
			l.tokens--
			l.mu.Unlock()
			return nil
		}
		wait := time.Duration((1-l.tokens)/l.rate*float64(time.Second)) + time.Millisecond
		l.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
