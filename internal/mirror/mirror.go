// Package mirror is the mirror contract: a mirror serves GET|HEAD
// <blob_base><hex> and nothing else.
package mirror

import (
	"context"
	"io"
	"net/http"

	"github.com/drycc/signpost/internal/probe"
)

// Mirror is one object-storage endpoint.
type Mirror struct {
	Name     string
	BlobBase string
	Weight   float64
}

// New returns a mirror with the given coordinates.
func New(name, blobBase string, weight float64) Mirror {
	return Mirror{Name: name, BlobBase: blobBase, Weight: weight}
}

// URL is the permanent URL of a blob, given its digest hex.
func (m Mirror) URL(hex string) string {
	return m.BlobBase + hex
}

// Probe issues HEAD <blob_base><hex> and classifies the answer.
func (m Mirror) Probe(ctx context.Context, client *http.Client, hex string) probe.Result {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, m.URL(hex), nil)
	if err != nil {
		return probe.Failed
	}
	resp, err := client.Do(req)
	if err != nil {
		return probe.Failed
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return probe.Present
	case resp.StatusCode == http.StatusNotFound:
		return probe.Absent
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return probe.Failed
	case resp.StatusCode >= 400:
		return probe.Refused
	default:
		return probe.Failed
	}
}

// Check issues HEAD <blob_base> for the health loop. Any HTTP answer other than
// 5xx counts as reachable; a connection error counts as a failure.
func (m Mirror) Check(ctx context.Context, client *http.Client) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, m.BlobBase, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	return resp.StatusCode < 500
}
