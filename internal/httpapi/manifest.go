package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/drycc/signpost/internal/config"
	"github.com/drycc/signpost/internal/origin"
	"github.com/drycc/signpost/internal/proxy"
)

// maxManifestSize bounds what is read into memory. A manifest larger than this
// is streamed but not cached. It is a variable so a test can lower it.
var maxManifestSize int64 = 8 << 20

// handleManifest serves a manifest from the origin and caches it by digest.
// It never redirects.
func (h *Handler) handleManifest(w http.ResponseWriter, r *http.Request, repo, ref string) {
	if !isDigest(ref) && len(ref) > 0 {
		for _, c := range ref {
			if c == '/' || c == ':' {
				http.Error(w, "invalid manifest reference", http.StatusBadRequest)
				return
			}
		}
	}

	if isDigest(ref) {
		if cached, ok := h.manifests.lookupDigest(repo, ref); ok {
			h.writeManifest(w, r, cached)
			return
		}
	} else if digest, ok := h.manifests.lookupTag(repo, ref); ok {
		if cached, ok := h.manifests.lookupDigest(repo, digest); ok {
			h.writeManifest(w, r, cached)
			return
		}
	}

	target, err := h.origin.Endpoint("/v2/" + repo + "/manifests/" + url.PathEscape(ref))
	if err != nil {
		h.badGateway(w, r, err)
		return
	}
	resp, err := h.origin.Do(r.Context(), r.Method, target, nil, 0, r.Header)
	if err != nil {
		h.badGateway(w, r, err)
		return
	}
	if resp.StatusCode >= 500 {
		_ = resp.Body.Close()
		h.logger(r.Context()).Error("origin manifest request failed", "repo", repo, "ref", ref, "status", resp.StatusCode)
		http.Error(w, "origin unavailable", http.StatusBadGateway)
		return
	}
	if resp.StatusCode != http.StatusOK || r.Method == http.MethodHead {
		// An origin error, a challenge or a HEAD passes through untouched.
		if err := proxy.CopyResponse(w, resp, nil); err != nil {
			h.logger(r.Context()).Warn("copying manifest response failed", "error", err)
		}
		return
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestSize+1))
	if err != nil {
		_ = resp.Body.Close()
		h.badGateway(w, r, err)
		return
	}
	if int64(len(body)) > maxManifestSize {
		// Too large to cache. Serve the bytes already read plus the remainder;
		// never hand the client a truncated manifest.
		if contentType := resp.Header.Get("Content-Type"); contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		if digest := resp.Header.Get("Docker-Content-Digest"); digest != "" {
			w.Header().Set("Docker-Content-Digest", digest)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		_, err := io.Copy(w, resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			h.logger(r.Context()).Warn("streaming a large manifest failed", "error", err)
		}
		return
	}
	_ = resp.Body.Close()
	digest := resp.Header.Get("Docker-Content-Digest")
	mediaType := resp.Header.Get("Content-Type")
	if digest == "" {
		sum := sha256.Sum256(body)
		digest = "sha256:" + hex.EncodeToString(sum[:])
	}
	if isDigest(digest) {
		h.manifests.storeDigest(repo, digest, cachedManifest{body: body, mediaType: mediaType})
		if !isDigest(ref) {
			h.manifests.storeTag(repo, ref, digest)
		}
	}
	h.writeManifest(w, r, cachedManifest{body: body, mediaType: mediaType, digest: digest})
}

// writeManifest answers a manifest request from cache or from bytes already
// fetched, preserving Content-Type and Docker-Content-Digest.
func (h *Handler) writeManifest(w http.ResponseWriter, r *http.Request, m cachedManifest) {
	if m.mediaType != "" {
		w.Header().Set("Content-Type", m.mediaType)
	}
	if m.digest != "" {
		w.Header().Set("Docker-Content-Digest", m.digest)
	}
	w.Header().Set("Content-Length", itoa(len(m.body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(m.body)
	}
}

// handleTagsList proxies the tag listing from the origin.
func (h *Handler) handleTagsList(w http.ResponseWriter, r *http.Request, repo string) {
	target, err := h.origin.Endpoint("/v2/" + repo + "/tags/list")
	if err != nil {
		h.badGateway(w, r, err)
		return
	}
	resp, err := h.origin.Do(r.Context(), r.Method, target, nil, 0, r.Header)
	if err != nil {
		h.badGateway(w, r, err)
		return
	}
	if resp.StatusCode >= 500 {
		_ = resp.Body.Close()
		http.Error(w, "origin unavailable", http.StatusBadGateway)
		return
	}
	if err := proxy.CopyResponse(w, resp, nil); err != nil {
		h.logger(r.Context()).Warn("copying tag list failed", "error", err)
	}
}

// handleManifestPut proxies the manifest write and queues the mirroring work.
// The body is read into memory only when it can be a manifest: images are a few
// hundred kilobytes, and the read is bounded.
func (h *Handler) handleManifestPut(w http.ResponseWriter, r *http.Request, repo, ref string) {
	target, err := h.origin.Endpoint("/v2/" + repo + "/manifests/" + url.PathEscape(ref))
	if err != nil {
		h.badGateway(w, r, err)
		return
	}
	if r.ContentLength > maxManifestSize {
		body := proxy.InboundBody(w, r, proxy.StreamIdleTimeout)
		resp, err := h.origin.Do(r.Context(), http.MethodPut, target, body, r.ContentLength, r.Header)
		if err != nil {
			h.badGateway(w, r, err)
			return
		}
		if err := proxy.CopyResponse(w, resp, nil); err != nil {
			h.logger(r.Context()).Warn("copying manifest response failed", "error", err)
		}
		return
	}
	inbound := proxy.InboundBody(w, r, proxy.StreamIdleTimeout)
	body, err := io.ReadAll(io.LimitReader(inbound, maxManifestSize+1))
	if err != nil {
		http.Error(w, "reading manifest failed", http.StatusBadRequest)
		return
	}
	if int64(len(body)) > maxManifestSize {
		// Too large to inspect. Forward what was read plus the remainder and
		// skip the mirroring enqueue, rather than forwarding a truncated body.
		stream := io.MultiReader(bytes.NewReader(body), inbound)
		resp, err := h.origin.Do(r.Context(), http.MethodPut, target, stream, r.ContentLength, r.Header)
		if err != nil {
			h.badGateway(w, r, err)
			return
		}
		if err := proxy.CopyResponse(w, resp, nil); err != nil {
			h.logger(r.Context()).Warn("copying manifest response failed", "error", err)
		}
		return
	}
	resp, err := h.origin.Do(r.Context(), http.MethodPut, target, bytes.NewReader(body), int64(len(body)), r.Header)
	if err != nil {
		h.badGateway(w, r, err)
		return
	}
	if err := proxy.CopyResponse(w, resp, nil); err != nil {
		h.logger(r.Context()).Warn("copying manifest response failed", "error", err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if !isDigest(ref) {
			h.manifests.deleteTag(repo, ref)
		}
		h.enqueueManifest(r.Context(), repo, ref, body, resp.Header.Get("Docker-Content-Digest"))
	}
}

// enqueueManifest records the mirroring work for a manifest the origin accepted.
func (h *Handler) enqueueManifest(ctx context.Context, repo, ref string, body []byte, digest string) {
	if h.enqueue == nil {
		return
	}
	if digest == "" {
		sum := sha256.Sum256(body)
		digest = "sha256:" + hex.EncodeToString(sum[:])
	}
	if !isDigest(digest) {
		h.logger(ctx).Warn("origin manifest digest is unusable", "repo", repo, "digest", digest)
		return
	}
	targets := []string{}
	if h.targets != nil {
		targets = h.targets()
	}
	if len(targets) == 0 {
		return
	}
	manifest, err := origin.ParseManifest(body)
	if err != nil {
		h.logger(ctx).Warn("manifest could not be parsed for mirroring", "repo", repo, "error", err)
		return
	}
	tag := ""
	if !isDigest(ref) {
		tag = ref
	}
	jobs := []EnqueueRequest{{
		Kind: KindManifest, Digest: digest, Repo: repo, Tag: tag, Priority: PriorityNormal,
	}}
	if manifest.IsIndex() {
		for _, child := range manifest.Children() {
			jobs = append(jobs, EnqueueRequest{
				Kind: KindManifest, Digest: child.Digest, Repo: repo, Priority: PriorityNormal,
			})
		}
	} else {
		for _, blob := range manifest.Blobs() {
			jobs = append(jobs, EnqueueRequest{
				Kind: KindBlob, Digest: blob.Digest, Repo: repo, Priority: PriorityNormal,
			})
		}
	}
	for _, job := range jobs {
		for _, target := range targets {
			job.Target = target
			if err := h.enqueue.Enqueue(ctx, job); err != nil {
				h.logger(ctx).Warn("enqueue after manifest write failed",
					"target", target, "digest", job.Digest, "error", err)
			}
		}
	}
}

// signedURLTTL is the configured signed URL lifetime, capped at four minutes.
func signedURLTTL(cfg *config.Routing) time.Duration {
	ttl := cfg.Origin.SignedURLTTL
	if ttl <= 0 || ttl > config.MaxSignedURLTTL {
		ttl = config.MaxSignedURLTTL
	}
	return ttl
}
