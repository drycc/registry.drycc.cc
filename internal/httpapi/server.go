// Package httpapi serves the public HTTP contract: static routes, the token
// endpoint, the upload proxy, manifests and blob redirects.
package httpapi

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/drycc/distribution/internal/config"
	"github.com/drycc/distribution/internal/origin"
	"github.com/drycc/distribution/internal/proxy"
)

// Handler is the root HTTP handler of distributiond.
type Handler struct {
	cfg      func() *config.Routing
	origin   *origin.Client
	sessions *proxy.Sessions
	limiter  *rateLimiter
	log      *slog.Logger
	mux      *http.ServeMux
}

// New builds the handler over the live configuration accessor.
func New(cfg func() *config.Routing, log *slog.Logger) *Handler {
	if log == nil {
		log = slog.Default()
	}
	h := &Handler{
		cfg:      cfg,
		sessions: proxy.NewSessions(proxy.SessionTTL),
		limiter:  newRateLimiter(tokenRate, tokenBurst),
		log:      log,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", h.handleInfo)
	mux.HandleFunc("GET /privacy", h.handlePrivacy)
	mux.HandleFunc("GET /healthz", h.handleHealth)
	mux.HandleFunc("GET /token", h.handleToken)
	mux.HandleFunc("GET /v2", h.handleBase)
	mux.HandleFunc("GET /v2/{$}", h.handleBase)
	mux.HandleFunc("/v2/{rest...}", h.handleV2)
	mux.HandleFunc("/", h.handleNotFound)
	h.origin = origin.New(func() config.Origin { return h.cfg().Origin }, nil)
	h.mux = mux
	return h
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

// Sessions exposes the upload session table so the server can sweep it.
func (h *Handler) Sessions() *proxy.Sessions { return h.sessions }

func (h *Handler) handleInfo(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, h.cfg().InfoURL, http.StatusTemporaryRedirect)
}

func (h *Handler) handlePrivacy(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, h.cfg().PrivacyURL, http.StatusTemporaryRedirect)
}

func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleNotFound(w http.ResponseWriter, r *http.Request) {
	http.NotFound(w, r)
}

func (h *Handler) badGateway(w http.ResponseWriter, r *http.Request, err error) {
	h.log.Error("origin request failed", "method", r.Method, "path", r.URL.Path, "error", err)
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
		if !origin.IsRepositoryAllowed(cfg.Origin.AllowedRepositoryPrefix, repo) {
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
		if !origin.IsRepositoryAllowed(cfg.Origin.AllowedRepositoryPrefix, repo) {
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
		if !origin.IsRepositoryAllowed(cfg.Origin.AllowedRepositoryPrefix, repo) || ref == "" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodPut:
			h.handleManifestPut(w, r, repo, ref)
		case http.MethodGet, http.MethodHead:
			http.Error(w, "manifest serving is not implemented yet", http.StatusNotImplemented)
		default:
			methodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPut)
		}
		return
	}

	// Blob paths.
	if repo, digest, ok := cutMiddle(rest, "/blobs/"); ok {
		if !origin.IsRepositoryAllowed(cfg.Origin.AllowedRepositoryPrefix, repo) || digest == "" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			http.Error(w, "blob routing is not implemented yet", http.StatusNotImplemented)
		default:
			methodNotAllowed(w, http.MethodGet, http.MethodHead)
		}
		return
	}

	// Tag listing.
	if repo, ok := strings.CutSuffix(rest, "/tags/list"); ok {
		if !origin.IsRepositoryAllowed(cfg.Origin.AllowedRepositoryPrefix, repo) {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			http.Error(w, "tag listing is not implemented yet", http.StatusNotImplemented)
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
