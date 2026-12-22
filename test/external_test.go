//go:build external

// Package test holds the opt-in harnesses that reach the network. Nothing here
// runs under make test; every test is skipped without GHCR_PAT.
package test

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

// TestOriginProtocolConstraints verifies the origin behaviours the data plane
// depends on, against the real origin. It is guarded by GHCR_PAT.
func TestOriginProtocolConstraints(t *testing.T) {
	pat := os.Getenv("GHCR_PAT")
	if pat == "" {
		t.Skip("GHCR_PAT is not set")
	}
	registry := envOr("ORIGIN_REGISTRY", "https://ghcr.io")
	repo := envOr("EXTERNAL_REPO", "drycc/controller")

	// The origin challenges an unauthenticated /v2/.
	resp := do(t, http.MethodGet, registry+"/v2/", nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /v2/ = %d, want 401", resp.StatusCode)
	}
	if resp.Header.Get("WWW-Authenticate") == "" {
		t.Error("origin 401 carries no bearer challenge")
	}

	token := fetchToken(t, registry, repo, nil)
	if token == "" {
		header := http.Header{}
		credentials := envOr("GHCR_USERNAME", "drycc") + ":" + pat
		header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(credentials)))
		token = fetchToken(t, registry, repo, header)
	}
	if token == "" {
		t.Skip("could not obtain an origin token for the test repository")
	}
	bearer := http.Header{"Authorization": {"Bearer " + token}}

	// The root rejects HEAD, which is why health checks use GET.
	if resp := do(t, http.MethodHead, registry+"/", bearer, ""); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Logf("HEAD / returned %d; the design records 405", resp.StatusCode)
	}

	// A manifest is served, not redirected, and carries its digest.
	manifest := do(t, http.MethodGet, registry+"/v2/"+repo+"/manifests/latest", bearer, "")
	if manifest.StatusCode != http.StatusOK {
		t.Fatalf("GET manifest = %d", manifest.StatusCode)
	}
	digest := manifest.Header.Get("Docker-Content-Digest")
	if digest == "" {
		t.Fatal("manifest response has no Docker-Content-Digest")
	}

	// The same manifest by digest resolves.
	if resp := do(t, http.MethodGet, registry+"/v2/"+repo+"/manifests/"+digest, bearer, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET manifest by digest = %d", resp.StatusCode)
	}

	// A blob GET redirects to a signed URL; a blob HEAD does not.
	blobDigest := firstBlobDigest(t, registry, repo, digest, bearer)
	if blobDigest == "" {
		t.Skip("could not resolve a blob digest from the manifest")
	}
	if resp := do(t, http.MethodGet, registry+"/v2/"+repo+"/blobs/"+blobDigest, bearer, ""); resp.StatusCode < 300 || resp.StatusCode >= 400 {
		t.Errorf("GET blob = %d, want a redirect", resp.StatusCode)
	} else if resp.Header.Get("Location") == "" {
		t.Error("blob redirect carries no Location")
	}
	if resp := do(t, http.MethodHead, registry+"/v2/"+repo+"/blobs/"+blobDigest, bearer, ""); resp.StatusCode != http.StatusOK {
		t.Errorf("HEAD blob = %d, want 200", resp.StatusCode)
	}
}

// firstBlobDigest resolves the first layer of an image manifest, following one
// index level.
func firstBlobDigest(t *testing.T, registry, repo, digest string, header http.Header) string {
	t.Helper()
	resp := do(t, http.MethodGet, registry+"/v2/"+repo+"/manifests/"+digest, header, "")
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return ""
	}
	var manifest struct {
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
		Layers []struct {
			Digest string `json:"digest"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		return ""
	}
	if len(manifest.Manifests) > 0 {
		return firstBlobDigest(t, registry, repo, manifest.Manifests[0].Digest, header)
	}
	if len(manifest.Layers) > 0 {
		return manifest.Layers[0].Digest
	}
	return ""
}

func fetchToken(t *testing.T, registry, repo string, header http.Header) string {
	t.Helper()
	base, err := url.Parse(registry)
	if err != nil {
		t.Fatal(err)
	}
	tokenURL := base.Scheme + "://" + base.Host + "/token?service=" + base.Host +
		"&scope=repository:" + repo + ":pull"
	resp := do(t, http.MethodGet, tokenURL, header, "")
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var payload struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return ""
	}
	return payload.Token
}

// do performs one request without following redirects.
func do(t *testing.T, method, target string, header http.Header, accept string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	for key, values := range header {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	return resp
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
