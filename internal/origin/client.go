// Package origin talks to the authoritative registry: the token endpoint, the
// write path, manifests and signed blob URLs.
package origin

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/drycc/signpost/internal/config"
)

// Client sends requests to the origin. The configuration is read on every call
// so a SIGHUP reload takes effect without rebuilding the client.
type Client struct {
	cfg  func() config.Origin
	http *http.Client
}

// New returns a client bound to the live origin configuration.
func New(cfg func() config.Origin, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Transport: DefaultTransport()}
	}
	return &Client{cfg: cfg, http: httpClient}
}

// DefaultTransport returns the origin transport with the default header timeout.
func DefaultTransport() *http.Transport {
	return Transport(config.DefaultOriginHeaderTimeout)
}

// Transport returns the transport used for origin requests. Header timeouts
// are bounded by headerTimeout (zero uses the default); body streaming is
// paced by the client.
func Transport(headerTimeout time.Duration) *http.Transport {
	if headerTimeout <= 0 {
		headerTimeout = config.DefaultOriginHeaderTimeout
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = headerTimeout
	t.ExpectContinueTimeout = ExpectContinueTimeout
	return t
}

// Registry returns the origin base URL.
func (c *Client) Registry() (*url.URL, error) {
	return url.Parse(c.cfg().Registry)
}

// Service is the origin service name presented to the token endpoint.
func (c *Client) Service() string {
	u, err := url.Parse(c.cfg().Registry)
	if err != nil {
		return ""
	}
	return u.Host
}

// TokenURL builds the origin token URL for an inbound /token query. The base
// URL comes from configuration only; the service parameter is rewritten to the
// origin service and every other parameter is passed through.
func (c *Client) TokenURL(inbound url.Values) (string, error) {
	base, err := url.Parse(c.cfg().TokenURL)
	if err != nil {
		return "", fmt.Errorf("origin token_url: %w", err)
	}
	q := base.Query()
	for k, values := range inbound {
		if k == "service" {
			continue
		}
		q[k] = append([]string(nil), values...)
	}
	q.Set("service", c.Service())
	base.RawQuery = q.Encode()
	return base.String(), nil
}

// Endpoint resolves an origin path against the registry base.
func (c *Client) Endpoint(path string) (string, error) {
	base, err := c.Registry()
	if err != nil {
		return "", fmt.Errorf("origin registry: %w", err)
	}
	ref, err := url.Parse(path)
	if err != nil {
		return "", err
	}
	return base.ResolveReference(ref).String(), nil
}

// Do sends one request to target. The body is streamed, never buffered, and
// the response body is bounded by a read deadline rather than by size.
func (c *Client) Do(ctx context.Context, method, target string, body io.Reader, contentLength int64, header http.Header) (*http.Response, error) {
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		cancel()
		return nil, err
	}
	req.ContentLength = contentLength
	CopyRequestHeaders(req.Header, header)
	resp, err := c.http.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = IdleBody(resp.Body, BodyIdleTimeout, cancel)
	return resp, nil
}

// Hop-by-hop headers are connection-scoped and never forwarded.
var hopHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
}

// CopyRequestHeaders copies end-to-end request headers.
func CopyRequestHeaders(dst, src http.Header) {
	for k, values := range src {
		if hopHeaders[http.CanonicalHeaderKey(k)] {
			continue
		}
		dst[k] = append([]string(nil), values...)
	}
}

// CopyResponseHeaders copies end-to-end response headers.
func CopyResponseHeaders(dst, src http.Header) {
	for k, values := range src {
		if hopHeaders[http.CanonicalHeaderKey(k)] {
			continue
		}
		dst[k] = append([]string(nil), values...)
	}
}

// repositoryComponent is the OCI distribution path component grammar. It
// admits only lowercase alphanumerics separated by single separators, so a
// segment can never be ".", "..", empty, or carry an escape sequence.
var repositoryComponent = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*$`)

// tagPattern is the OCI distribution tag grammar.
var tagPattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)

// IsRepositoryAllowed reports whether repo names a repository under one of
// the configured prefixes. The repository path is passed to the origin
// verbatim, so it must match the distribution grammar exactly: percent escapes,
// path traversal, empty segments, trailing slashes and uppercase are refused,
// which also stops a doubly-encoded dot segment from surviving into the origin
// URL.
func IsRepositoryAllowed(prefixes []string, repo string) bool {
	for _, prefix := range prefixes {
		if prefix == "" {
			continue
		}
		if strings.HasPrefix(repo, prefix) && len(repo) > len(prefix) &&
			validRepositoryPath(repo[len(prefix):]) {
			return true
		}
	}
	return false
}

func validRepositoryPath(path string) bool {
	for _, segment := range strings.Split(path, "/") {
		if !repositoryComponent.MatchString(segment) {
			return false
		}
	}
	return true
}

// IsTagAllowed reports whether ref is a valid tag name.
func IsTagAllowed(ref string) bool { return tagPattern.MatchString(ref) }
