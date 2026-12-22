package httpapi

import (
	"fmt"
	"net/http"
	"net/url"

	"github.com/drycc/distribution/internal/proxy"
)

// handleUploadCreate starts an origin upload session and rewrites its Location
// to this host.
func (h *Handler) handleUploadCreate(w http.ResponseWriter, r *http.Request, repo string) {
	target, err := h.origin.Endpoint("/v2/" + repo + "/blobs/uploads/")
	if err != nil {
		h.badGateway(w, r, err)
		return
	}
	resp, err := h.origin.Do(r.Context(), http.MethodPost, target, r.Body, r.ContentLength, r.Header)
	if err != nil {
		h.badGateway(w, r, err)
		return
	}
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusCreated {
		if err := proxy.CopyResponse(w, resp, nil); err != nil {
			h.log.Warn("copying origin response failed", "error", err)
		}
		return
	}
	location := resp.Header.Get("Location")
	if location == "" {
		_ = resp.Body.Close()
		h.log.Error("origin upload session without Location", "repo", repo)
		http.Error(w, "origin did not return an upload location", http.StatusBadGateway)
		return
	}
	originURL, err := resolveLocation(target, location)
	if err != nil {
		_ = resp.Body.Close()
		h.badGateway(w, r, err)
		return
	}
	sessionBase, originQuery := splitQuery(originURL)
	id, err := h.sessions.Add(repo, sessionBase)
	if err != nil {
		_ = resp.Body.Close()
		h.log.Error("creating upload session failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	local := h.localUploadURL(r, repo, id, originQuery)
	if err := proxy.CopyResponse(w, resp, func(header http.Header) {
		header.Set("Location", local)
	}); err != nil {
		h.log.Warn("copying origin response failed", "error", err)
	}
}

// handleUpload streams a PATCH or PUT to the origin session. The body is
// copied, never buffered.
func (h *Handler) handleUpload(w http.ResponseWriter, r *http.Request, repo, id string) {
	sess, ok := h.sessions.Get(id)
	if !ok || sess.Repo != repo {
		http.NotFound(w, r)
		return
	}
	target := withQuery(sess.OriginURL, r.URL.RawQuery)
	resp, err := h.origin.Do(r.Context(), r.Method, target, r.Body, r.ContentLength, r.Header)
	if err != nil {
		h.badGateway(w, r, err)
		return
	}
	if r.Method == http.MethodPut && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		want := r.URL.Query().Get("digest")
		got := resp.Header.Get("Docker-Content-Digest")
		if want != "" && got != want {
			h.log.Error("origin digest mismatch after upload",
				"repo", repo, "requested", want, "origin", got)
		}
		h.sessions.Delete(id)
	}

	// The origin may rotate its session state; hand the new state to the client
	// through a rewritten Location.
	var rewritten string
	if location := resp.Header.Get("Location"); location != "" {
		if originURL, err := resolveLocation(target, location); err == nil {
			base, query := splitQuery(originURL)
			h.sessions.SetOrigin(id, base)
			rewritten = h.localUploadURL(r, repo, id, query)
		}
	}
	if err := proxy.CopyResponse(w, resp, func(header http.Header) {
		if rewritten != "" {
			header.Set("Location", rewritten)
		}
	}); err != nil {
		h.log.Warn("copying origin response failed", "error", err)
	}
}

// handleManifestPut proxies the manifest write. Parsing and sync enqueueing are
// added with the sync worker.
func (h *Handler) handleManifestPut(w http.ResponseWriter, r *http.Request, repo, ref string) {
	target, err := h.origin.Endpoint("/v2/" + repo + "/manifests/" + url.PathEscape(ref))
	if err != nil {
		h.badGateway(w, r, err)
		return
	}
	resp, err := h.origin.Do(r.Context(), http.MethodPut, target, r.Body, r.ContentLength, r.Header)
	if err != nil {
		h.badGateway(w, r, err)
		return
	}
	if err := proxy.CopyResponse(w, resp, nil); err != nil {
		h.log.Warn("copying origin response failed", "error", err)
	}
}

// localUploadURL is the session URL presented to the client.
func (h *Handler) localUploadURL(r *http.Request, repo, id, query string) string {
	u := fmt.Sprintf("%s://%s/v2/%s/blobs/uploads/%s", requestScheme(r), r.Host, repo, id)
	if query != "" {
		u += "?" + query
	}
	return u
}

// resolveLocation resolves an origin Location, absolute or relative, against
// the request that produced it.
func resolveLocation(target, location string) (string, error) {
	base, err := url.Parse(target)
	if err != nil {
		return "", err
	}
	ref, err := url.Parse(location)
	if err != nil {
		return "", err
	}
	return base.ResolveReference(ref).String(), nil
}

// splitQuery separates a URL from its raw query.
func splitQuery(raw string) (base, query string) {
	u, err := url.Parse(raw)
	if err != nil {
		return raw, ""
	}
	query = u.RawQuery
	u.RawQuery = ""
	return u.String(), query
}

// withQuery replaces a URL's query.
func withQuery(raw, query string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.RawQuery = query
	return u.String()
}
