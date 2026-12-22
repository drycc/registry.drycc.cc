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
)

// Credential is the origin credential used by the sync worker. The routing
// process never holds one.
type Credential struct {
	Username string
	Password string
}

// Token asks the origin token endpoint for a pull token for repo. An anonymous
// token is requested when cred is nil.
func (c *Client) Token(ctx context.Context, repo string, cred *Credential) (string, error) {
	return c.TokenScope(ctx, "repository:"+repo+":pull", cred)
}

// TokenScope asks for a token with an explicit scope.
func (c *Client) TokenScope(ctx context.Context, scope string, cred *Credential) (string, error) {
	target, err := c.TokenURL(url.Values{"scope": {scope}})
	if err != nil {
		return "", err
	}
	header := http.Header{}
	if cred != nil {
		header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(cred.Username+":"+cred.Password)))
	}
	resp, err := c.Do(ctx, http.MethodGet, target, nil, 0, header)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("origin token endpoint returned %d", resp.StatusCode)
	}
	var payload struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", fmt.Errorf("decode token response: %w", err)
	}
	if payload.Token != "" {
		return payload.Token, nil
	}
	if payload.AccessToken != "" {
		return payload.AccessToken, nil
	}
	return "", fmt.Errorf("origin token endpoint returned no token")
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
		return nil, "", "", fmt.Errorf("origin manifest %s:%s returned %d", repo, ref, resp.StatusCode)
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
		return 0, fmt.Errorf("origin blob HEAD %s@%s returned %d", repo, digest, resp.StatusCode)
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
		return nil, 0, fmt.Errorf("origin blob GET %s@%s returned %d", repo, digest, resp.StatusCode)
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
