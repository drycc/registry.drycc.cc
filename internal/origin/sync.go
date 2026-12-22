package origin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Credential is the origin credential used by the sync worker. The routing
// process never holds one.
type Credential struct {
	Username string
	Password string
}

// StatusError is a non-success HTTP status from the origin, so callers can
// branch on 401 and refresh a token.
type StatusError struct {
	Op   string
	Code int
}

func (e *StatusError) Error() string { return fmt.Sprintf("%s: origin returned %d", e.Op, e.Code) }

// Token is a pull token and its lifetime.
type Token struct {
	Value     string
	ExpiresIn time.Duration
}

// Token asks the origin token endpoint for a pull token for repo. An anonymous
// token is requested when cred is nil.
func (c *Client) Token(ctx context.Context, repo string, cred *Credential) (string, error) {
	token, err := c.TokenWithExpiry(ctx, "repository:"+repo+":pull", cred)
	return token.Value, err
}

// TokenScope asks for a token with an explicit scope.
func (c *Client) TokenScope(ctx context.Context, scope string, cred *Credential) (string, error) {
	token, err := c.TokenWithExpiry(ctx, scope, cred)
	return token.Value, err
}

// TokenWithExpiry asks for a token and reports how long it is valid.
func (c *Client) TokenWithExpiry(ctx context.Context, scope string, cred *Credential) (Token, error) {
	target, err := c.TokenURL(url.Values{"scope": {scope}})
	if err != nil {
		return Token{}, err
	}
	header := http.Header{}
	if cred != nil {
		header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(cred.Username+":"+cred.Password)))
	}
	resp, err := c.Do(ctx, http.MethodGet, target, nil, 0, header)
	if err != nil {
		return Token{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return Token{}, &StatusError{Op: "token", Code: resp.StatusCode}
	}
	var payload struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return Token{}, fmt.Errorf("decode token response: %w", err)
	}
	value := payload.Token
	if value == "" {
		value = payload.AccessToken
	}
	if value == "" {
		return Token{}, fmt.Errorf("origin token endpoint returned no token")
	}
	expires := time.Duration(payload.ExpiresIn) * time.Second
	if expires <= 0 {
		expires = 5 * time.Minute
	}
	return Token{Value: value, ExpiresIn: expires}, nil
}

func bearer(token string) http.Header {
	header := http.Header{}
	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	return header
}

// FetchManifest reads a manifest by reference and returns its bytes, media
// type and digest.
func (c *Client) FetchManifest(ctx context.Context, repo, ref, token string) (body []byte, mediaType, digest string, err error) {
	target, err := c.Endpoint("/v2/" + repo + "/manifests/" + url.PathEscape(ref))
	if err != nil {
		return nil, "", "", err
	}
	header := bearer(token)
	header.Set("Accept", strings.Join([]string{
		MediaTypeOCIIndex, MediaTypeDockerList, MediaTypeOCIManifest, MediaTypeDockerManifest,
	}, ", "))
	resp, err := c.Do(ctx, http.MethodGet, target, nil, 0, header)
	if err != nil {
		return nil, "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, "", "", &StatusError{Op: "manifest " + repo + ":" + ref, Code: resp.StatusCode}
	}
	body, err = io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", "", err
	}
	return body, resp.Header.Get("Content-Type"), resp.Header.Get("Docker-Content-Digest"), nil
}

// BlobSize reads the blob's length from a HEAD request.
func (c *Client) BlobSize(ctx context.Context, repo, digest, token string) (int64, error) {
	target, err := c.Endpoint("/v2/" + repo + "/blobs/" + digest)
	if err != nil {
		return 0, err
	}
	resp, err := c.Do(ctx, http.MethodHead, target, nil, 0, bearer(token))
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, &StatusError{Op: "blob HEAD " + repo + "@" + digest, Code: resp.StatusCode}
	}
	if resp.ContentLength < 0 {
		return 0, fmt.Errorf("origin blob HEAD %s@%s has no Content-Length", repo, digest)
	}
	return resp.ContentLength, nil
}

// FetchBlob streams a blob from the origin, following the redirect to the
// signed URL.
func (c *Client) FetchBlob(ctx context.Context, repo, digest, token string) (io.ReadCloser, int64, error) {
	target, err := c.Endpoint("/v2/" + repo + "/blobs/" + digest)
	if err != nil {
		return nil, 0, err
	}
	resp, err := c.Do(ctx, http.MethodGet, target, nil, 0, bearer(token))
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, 0, &StatusError{Op: "blob GET " + repo + "@" + digest, Code: resp.StatusCode}
	}
	size := resp.ContentLength
	if size < 0 {
		if raw := resp.Header.Get("Content-Length"); raw != "" {
			if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil {
				size = parsed
			}
		}
	}
	return resp.Body, size, nil
}

// Tags lists the tags of a repository.
func (c *Client) Tags(ctx context.Context, repo, token string) ([]string, error) {
	target, err := c.Endpoint("/v2/" + repo + "/tags/list")
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(ctx, http.MethodGet, target, nil, 0, bearer(token))
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("origin tags %s returned %d", repo, resp.StatusCode)
	}
	var payload struct {
		Tags []string `json:"tags"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Tags, nil
}

// Catalog lists the repositories the origin exposes. An origin that does not
// implement the catalog returns an error; the caller falls back to the queue.
func (c *Client) Catalog(ctx context.Context, token string) ([]string, error) {
	target, err := c.Endpoint("/v2/_catalog")
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(ctx, http.MethodGet, target, nil, 0, bearer(token))
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("origin catalog returned %d", resp.StatusCode)
	}
	var payload struct {
		Repositories []string `json:"repositories"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Repositories, nil
}
