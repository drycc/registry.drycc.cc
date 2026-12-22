package httpapi

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/drycc/signpost/internal/origin"
	"github.com/drycc/signpost/internal/proxy"
)

// Token endpoint limits from the design specification, section 5.7.
const (
	tokenRate  = 10.0
	tokenBurst = 50.0
)

// handleBase answers /v2/ with the bearer challenge, or 200 when a bearer
// token is present.
func (h *Handler) handleBase(w http.ResponseWriter, r *http.Request) {
	if !hasBearer(r) {
		host := r.Host
		realm := fmt.Sprintf("%s://%s/token", requestScheme(r), host)
		w.Header().Set("WWW-Authenticate",
			fmt.Sprintf(`Bearer realm="%s",service="%s"`, realm, host))
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	w.WriteHeader(http.StatusOK)
}

func hasBearer(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ")
}

// handleToken forwards the token request to the configured origin token URL.
// The origin response is returned unchanged.
func (h *Handler) handleToken(w http.ResponseWriter, r *http.Request) {
	if !h.limiter.Allow(clientIP(r)) {
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	prefixes := h.cfg().Origin.AllowedRepositoryPrefixes
	for _, scope := range r.URL.Query()["scope"] {
		if !scopeAllowed(scope, prefixes) {
			http.Error(w, "scope not allowed", http.StatusForbidden)
			return
		}
	}
	target, err := h.origin.TokenURL(r.URL.Query())
	if err != nil {
		h.badGateway(w, r, err)
		return
	}
	header := http.Header{}
	// Only the client credential and the response negotiation are forwarded.
	if auth := r.Header.Get("Authorization"); auth != "" {
		header.Set("Authorization", auth)
	}
	if accept := r.Header.Get("Accept"); accept != "" {
		header.Set("Accept", accept)
	}
	resp, err := h.origin.Do(r.Context(), http.MethodGet, target, nil, 0, header)
	if err != nil {
		h.badGateway(w, r, err)
		return
	}
	if err := proxy.CopyResponse(w, resp, nil); err != nil {
		h.log.Warn("copying token response failed", "error", err)
	}
}

// scopeAllowed accepts only repository scopes under a configured prefix with
// pull or pull,push actions.
func scopeAllowed(scope string, prefixes []string) bool {
	kind, rest, ok := strings.Cut(scope, ":")
	if !ok || kind != "repository" {
		return false
	}
	repo, actions, ok := strings.Cut(rest, ":")
	if !ok {
		return false
	}
	if !origin.IsRepositoryAllowed(prefixes, repo) {
		return false
	}
	return actions == "pull" || actions == "pull,push"
}

// requestScheme is the scheme the client used to reach this host.
func requestScheme(r *http.Request) string {
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		if i := strings.IndexByte(proto, ','); i >= 0 {
			proto = proto[:i]
		}
		proto = strings.TrimSpace(proto)
		if proto != "" {
			return proto
		}
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// clientIP is the address the service attributes a request to. The service is
// reached only through the local reverse proxy, which records the peer as the
// last X-Forwarded-For entry; earlier entries are client-supplied.
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

// rateLimiter is a per-key token bucket.
type rateLimiter struct {
	rate    float64
	burst   float64
	maxKeys int
	now     func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newRateLimiter(rate, burst float64) *rateLimiter {
	return &rateLimiter{
		rate:    rate,
		burst:   burst,
		maxKeys: 4096,
		now:     time.Now,
		buckets: make(map[string]*bucket),
	}
}

// Allow takes one token for key and reports whether the request may proceed.
func (l *rateLimiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.maxKeys {
			// Bounded table: start over rather than grow without limit.
			l.buckets = make(map[string]*bucket)
		}
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * l.rate
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
