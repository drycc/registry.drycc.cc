// Package httpapi serves the public HTTP contract: static routes, the token
// endpoint, the upload proxy, manifests and blob redirects.
package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/drycc/signpost/internal/config"
	"github.com/drycc/signpost/internal/obs"
	"github.com/drycc/signpost/internal/origin"
	"github.com/drycc/signpost/internal/probe"
	"github.com/drycc/signpost/internal/proxy"
	"github.com/drycc/signpost/internal/selection"
)

// Enqueue priorities understood by the sync queue.
const (
	PriorityLow    = 0
	PriorityNormal = 1
	PriorityHigh   = 2
)

// Kinds of sync job.
const (
	KindBlob     = "blob"
	KindManifest = "manifest"
)

// EnqueueRequest is one sync job request. distributiond writes probe misses and
// manifest writes into the queue; the sync worker owns the schema.
type EnqueueRequest struct {
	Kind     string
	Digest   string
	Repo     string
	Target   string
	Tag      string
	Priority int
}

// Enqueuer accepts a sync job.
type Enqueuer interface {
	Enqueue(ctx context.Context, req EnqueueRequest) error
}

// Handler is the root HTTP handler of signpostd.
type Handler struct {
	cfg     func() *config.Routing
	origin  *origin.Client
	log     *slog.Logger
	metrics *obs.Metrics

	// originBlob is used for blob requests that must not follow redirects, so
	// the signed URL can be captured.
	originBlob *http.Client
	probeHTTP  *http.Client

	sessions  *proxy.Sessions
	probes    *probe.Cache
	health    *selection.Health
	manifests *manifestCache
	signed    *signedURLCache
	limiter   *rateLimiter
	enqueue   Enqueuer
	targets   func() []string
	now       func() time.Time
	mux       *http.ServeMux
}

// Option configures optional collaborators.
type Option func(*Handler)

// WithEnqueuer wires the sync queue.
func WithEnqueuer(e Enqueuer) Option { return func(h *Handler) { h.enqueue = e } }

// WithMetrics wires the Prometheus collectors.
func WithMetrics(m *obs.Metrics) Option { return func(h *Handler) { h.metrics = m } }

// WithTargets wires the sync target names used when a manifest write has to be
// mirrored. Without it, only probe misses are queued.
func WithTargets(targets func() []string) Option { return func(h *Handler) { h.targets = targets } }

// WithClock overrides the clock used by the caches.
func WithClock(now func() time.Time) Option { return func(h *Handler) { h.now = now } }

// WithHealth overrides the health tracker, for example to share one with the
// health checker.
func WithHealth(health *selection.Health) Option {
	return func(h *Handler) { h.health = health }
}

// New builds the handler over the live configuration accessor.
func New(cfg func() *config.Routing, log *slog.Logger, opts ...Option) *Handler {
	if log == nil {
		log = slog.Default()
	}
	now := time.Now
	cur := cfg()
	health := selection.NewHealth(cur.Health.Failures, cur.Health.Recover)
	probeHTTP := &http.Client{Transport: origin.DefaultTransport(), Timeout: origin.ProbeTimeout}
	originTransport := origin.Transport(cur.Origin.HeaderTimeout)
	originBlob := &http.Client{
		Transport: originTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	h := &Handler{
		cfg:        cfg,
		log:        log,
		originBlob: originBlob,
		probeHTTP:  probeHTTP,
		sessions:   proxy.NewSessions(proxy.SessionTTL),
		health:     health,
		limiter:    newRateLimiter(tokenRate, tokenBurst),
		now:        now,
	}
	h.origin = origin.New(func() config.Origin { return h.cfg().Origin }, originBlob)
	for _, opt := range opts {
		opt(h)
	}
	h.probes = probe.New(probe.Config{
		TTLMissing: cur.Probe.TTLMissing,
		MaxMissing: cur.Probe.MaxMissingEntries,
		Threshold:  cur.Probe.BreakerThreshold,
		Cooldown:   cur.Probe.BreakerCooldown,
		Now:        func() time.Time { return h.now() },
	})
	h.manifests = newManifestCache(func() time.Time { return h.now() })
	h.signed = newSignedURLCache(func() time.Time { return h.now() })

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", h.handleInfo)
	mux.HandleFunc("GET /privacy", h.handlePrivacy)
	mux.HandleFunc("GET /healthz", h.handleHealth)
	mux.HandleFunc("GET /metrics", h.handleMetrics)
	mux.HandleFunc("GET /token", h.handleToken)
	mux.HandleFunc("GET /v2", h.handleBase)
	mux.HandleFunc("GET /v2/{$}", h.handleBase)
	mux.HandleFunc("/v2/{rest...}", h.handleV2)
	mux.HandleFunc("/", h.handleNotFound)
	h.mux = mux
	return h
}

// ServeHTTP implements http.Handler. Every request gets a trace id, returned
// in X-Request-Id and carried on the context for logs and redirect targets.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	traceID := obs.TraceID(r)
	w.Header().Set("X-Request-Id", traceID)
	ctx := obs.WithTraceID(r.Context(), traceID)
	ctx, route := obs.WithRouteInfo(ctx)
	r = r.WithContext(ctx)

	recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	h.mux.ServeHTTP(recorder, r)
	h.metrics.RecordRequest(r.Method, requestKind(r.URL.Path), route.Rule, route.Backend, recorder.status)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// Sessions exposes the upload session table so the server can sweep it.
func (h *Handler) Sessions() *proxy.Sessions { return h.sessions }

// Health exposes the mirror health tracker so the checker can share it.
func (h *Handler) Health() *selection.Health { return h.health }

// Probes exposes the probe cache so the sync worker can warm it.
func (h *Handler) Probes() *probe.Cache { return h.probes }

// Logger returns a logger carrying the request trace id.
func (h *Handler) logger(ctx context.Context) *slog.Logger {
	if id, ok := obs.TraceIDFrom(ctx); ok {
		return h.log.With("trace_id", id)
	}
	return h.log
}

func (h *Handler) handleInfo(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, h.cfg().InfoURL, http.StatusTemporaryRedirect)
}

func (h *Handler) handlePrivacy(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, h.cfg().PrivacyURL, http.StatusTemporaryRedirect)
}

func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// handleMetrics serves Prometheus metrics to a direct loopback peer only. A
// request that carries forwarding headers came through the reverse proxy, so it
// is refused even though the proxy itself connects from loopback.
func (h *Handler) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if !isLoopback(r.RemoteAddr) || r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Real-Ip") != "" {
		http.NotFound(w, r)
		return
	}
	if h.metrics == nil {
		http.NotFound(w, r)
		return
	}
	h.metrics.Handler().ServeHTTP(w, r)
}

func (h *Handler) handleNotFound(w http.ResponseWriter, r *http.Request) {
	http.NotFound(w, r)
}

func (h *Handler) badGateway(w http.ResponseWriter, r *http.Request, err error) {
	h.logger(r.Context()).Error("origin request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	http.Error(w, "origin unreachable", http.StatusBadGateway)
}

func methodNotAllowed(w http.ResponseWriter, allowed ...string) {
	w.Header().Set("Allow", strings.Join(allowed, ", "))
	w.WriteHeader(http.StatusMethodNotAllowed)
}

// handleV2 dispatches /v2/<rest> by path shape and method.
func (h *Handler) handleV2(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v2/")
	cfg := h.cfg()

	if rest == "_catalog" {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			http.NotFound(w, r)
		default:
			methodNotAllowed(w, http.MethodGet, http.MethodHead)
		}
		return
	}

	// Upload session creation: POST /v2/<name>/blobs/uploads/
	if repo, ok := strings.CutSuffix(rest, "/blobs/uploads/"); ok {
		if !origin.IsRepositoryAllowed(cfg.Origin.AllowedRepositoryPrefixes, repo) {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		h.handleUploadCreate(w, r, repo)
		return
	}

	// Upload session continuation: PATCH|PUT /v2/<name>/blobs/uploads/<id>
	if repo, id, ok := cutMiddle(rest, "/blobs/uploads/"); ok {
		if !origin.IsRepositoryAllowed(cfg.Origin.AllowedRepositoryPrefixes, repo) {
			http.NotFound(w, r)
			return
		}
		if id == "" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodPatch, http.MethodPut:
			h.handleUpload(w, r, repo, id)
		default:
			methodNotAllowed(w, http.MethodPatch, http.MethodPut)
		}
		return
	}

	// Manifest paths.
	if repo, ref, ok := cutMiddle(rest, "/manifests/"); ok {
		if !origin.IsRepositoryAllowed(cfg.Origin.AllowedRepositoryPrefixes, repo) || ref == "" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodPut:
			h.handleManifestPut(w, r, repo, ref)
		case http.MethodGet, http.MethodHead:
			h.handleManifest(w, r, repo, ref)
		default:
			methodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPut)
		}
		return
	}

	// Blob paths.
	if repo, digest, ok := cutMiddle(rest, "/blobs/"); ok {
		if !origin.IsRepositoryAllowed(cfg.Origin.AllowedRepositoryPrefixes, repo) || digest == "" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			h.handleBlob(w, r, repo, digest)
		default:
			methodNotAllowed(w, http.MethodGet, http.MethodHead)
		}
		return
	}

	// Tag listing.
	if repo, ok := strings.CutSuffix(rest, "/tags/list"); ok {
		if !origin.IsRepositoryAllowed(cfg.Origin.AllowedRepositoryPrefixes, repo) {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			h.handleTagsList(w, r, repo)
		default:
			methodNotAllowed(w, http.MethodGet, http.MethodHead)
		}
		return
	}

	http.NotFound(w, r)
}

// cutMiddle splits rest at the first occurrence of sep.
func cutMiddle(rest, sep string) (before, after string, ok bool) {
	before, after, ok = strings.Cut(rest, sep)
	return before, after, ok
}

// requestKind names the request class for metrics.
func requestKind(path string) string {
	switch {
	case path == "/token":
		return "token"
	case strings.HasSuffix(path, "/blobs/uploads/") || strings.Contains(path, "/blobs/uploads/"):
		return "upload"
	case strings.Contains(path, "/manifests/"):
		return "manifest"
	case strings.Contains(path, "/blobs/"):
		return "blob"
	case strings.HasSuffix(path, "/tags/list"):
		return "tags"
	case strings.HasPrefix(path, "/v2"):
		return "base"
	default:
		return "static"
	}
}

func isLoopback(remoteAddr string) bool {
	host := remoteAddr
	if i := strings.LastIndex(remoteAddr, ":"); i >= 0 {
		host = remoteAddr[:i]
	}
	host = strings.Trim(host, "[]")
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}
