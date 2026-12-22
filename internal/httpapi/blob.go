package httpapi

import (
	"context"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"

	"github.com/drycc/signpost/internal/config"
	"github.com/drycc/signpost/internal/mirror"
	"github.com/drycc/signpost/internal/obs"
	"github.com/drycc/signpost/internal/origin"
	"github.com/drycc/signpost/internal/probe"
	"github.com/drycc/signpost/internal/proxy"
	"github.com/drycc/signpost/internal/rules"
)

// handleBlob routes a blob request: probe the mirrors the rules select, redirect
// to the first that holds the content, and fall back to the origin. No branch
// invents a 404.
func (h *Handler) handleBlob(w http.ResponseWriter, r *http.Request, repo, digest string) {
	hexPart, ok := parseDigest(digest)
	if !ok {
		http.Error(w, "invalid digest", http.StatusBadRequest)
		return
	}
	cfg := h.cfg()
	log := h.logger(r.Context())
	traceID := ""
	if id, ok := obs.TraceIDFrom(r.Context()); ok {
		traceID = id
	}
	ip := clientAddr(r)
	group, ruleID := cfg.Match(r.Context(), ip, repo)
	route, _ := obs.RouteInfoFrom(r.Context())
	if route != nil {
		route.Rule = ruleID
	}

	if group != rules.TargetOrigin {
		for _, member := range cfg.Members(group, ip.String()) {
			mcfg, ok := cfg.Mirrors[member.Name]
			if !ok {
				continue
			}
			if !h.health.Healthy(member.Name) {
				continue
			}
			// An open breaker removes the mirror from selection even when the
			// digest is already known to be present there.
			if h.probes.Open(member.Name) {
				continue
			}
			m := mirror.New(member.Name, mcfg.BlobBase, member.Weight)
			started := h.now()
			// The probe is detached from the client: a client that gives up must
			// not be recorded as a mirror failure and must not open its breaker.
			probeCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), origin.ProbeTimeout)
			result := h.probes.Probe(probeCtx, member.Name, digest, func(ctx context.Context) probe.Result {
				return m.Probe(ctx, h.probeHTTP, hexPart)
			})
			cancel()
			h.metrics.RecordProbe(member.Name, result.String(), h.now().Sub(started).Seconds())
			h.metrics.SetBreakerOpen(member.Name, h.probes.Open(member.Name))

			switch result {
			case probe.Present:
				if route != nil {
					route.Backend = member.Name
				}
				log.Info("blob served from mirror",
					"method", r.Method, "repo", repo, "digest", digest,
					"rule", ruleID, "group", group, "backend", member.Name)
				if r.Method == http.MethodHead {
					h.mirrorHead(w, r, m, hexPart, digest)
					return
				}
				location := m.URL(hexPart)
				if traceID != "" {
					location += "?rid=" + url.QueryEscape(traceID)
				}
				w.Header().Set("Location", location)
				w.WriteHeader(http.StatusTemporaryRedirect)
				return
			case probe.Absent:
				// Mirror the content this client actually asked for, unless the
				// breaker is open: a down backend must not fill the queue.
				if h.enqueue != nil && !h.probes.Open(member.Name) {
					req := EnqueueRequest{
						Kind: KindBlob, Digest: digest, Repo: repo,
						Target: member.Name, Priority: PriorityHigh,
					}
					if err := h.enqueue.Enqueue(r.Context(), req); err != nil {
						log.Warn("enqueue from probe miss failed", "target", member.Name, "error", err)
					}
				}
			}
		}
	}

	h.serveOriginBlob(w, r, cfg, repo, digest, group)
}

// mirrorHead answers a HEAD from the mirror's own HEAD so the response carries
// the blob's size. Clients check an existing blob with HEAD before an upload; a
// 200 without Content-Length makes podman abandon the push.
func (h *Handler) mirrorHead(w http.ResponseWriter, r *http.Request, m mirror.Mirror, hexPart, digest string) {
	w.Header().Set("Docker-Content-Digest", digest)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodHead, m.URL(hexPart), nil)
	if err == nil {
		resp, reqErr := h.probeHTTP.Do(req)
		if reqErr == nil {
			defer func() {
				_ = resp.Body.Close()
			}()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				if resp.ContentLength >= 0 {
					w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
				}
				if contentType := resp.Header.Get("Content-Type"); contentType != "" {
					w.Header().Set("Content-Type", contentType)
				}
			}
		}
	}
	w.WriteHeader(http.StatusOK)
}

// originBlob falls back to the origin: a GET resolves the signed URL without
// following it, a HEAD is proxied as a HEAD and never downgraded to GET.
func (h *Handler) serveOriginBlob(w http.ResponseWriter, r *http.Request, cfg *config.Routing, repo, digest, group string) {
	log := h.logger(r.Context())
	target, err := h.origin.Endpoint("/v2/" + repo + "/blobs/" + digest)
	if err != nil {
		h.badGateway(w, r, err)
		return
	}

	if r.Method == http.MethodHead {
		resp, err := h.origin.Do(r.Context(), http.MethodHead, target, nil, 0, r.Header)
		if err != nil {
			h.badGateway(w, r, err)
			return
		}
		if err := proxy.CopyResponse(w, resp, nil); err != nil {
			log.Warn("copying origin HEAD failed", "error", err)
		}
		return
	}

	key := repo + "@" + digest
	if signed, ok := h.signed.Get(key); ok {
		w.Header().Set("Location", signed)
		w.WriteHeader(http.StatusTemporaryRedirect)
		return
	}

	if route, ok := obs.RouteInfoFrom(r.Context()); ok {
		route.Backend = "origin"
	}
	resp, err := h.origin.Do(r.Context(), http.MethodGet, target, nil, 0, r.Header)
	if err != nil {
		h.badGateway(w, r, err)
		return
	}
	if resp.StatusCode >= 500 {
		_ = resp.Body.Close()
		log.Error("origin blob request failed", "repo", repo, "digest", digest, "status", resp.StatusCode)
		http.Error(w, "origin unavailable", http.StatusBadGateway)
		return
	}
	if location := resp.Header.Get("Location"); resp.StatusCode >= 300 && resp.StatusCode < 400 && location != "" {
		_ = resp.Body.Close()
		resolved, err := resolveLocation(target, location)
		if err != nil {
			h.badGateway(w, r, err)
			return
		}
		h.signed.Put(key, resolved, signedURLTTL(cfg))
		log.Info("blob served from origin", "repo", repo, "digest", digest, "backend", "origin", "group", group)
		w.Header().Set("Location", resolved)
		w.WriteHeader(http.StatusTemporaryRedirect)
		return
	}
	// The origin answered with a body or with its own error; pass it through.
	if err := proxy.CopyResponse(w, resp, nil); err != nil {
		log.Warn("copying origin blob failed", "error", err)
	}
}

// clientAddr is the parsed client address used for rule matching.
func clientAddr(r *http.Request) netip.Addr {
	addr, err := netip.ParseAddr(clientIP(r))
	if err != nil {
		return netip.Addr{}
	}
	return addr
}

func itoa(n int) string { return strconv.Itoa(n) }
