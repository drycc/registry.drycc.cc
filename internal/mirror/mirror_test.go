package mirror

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/drycc/signpost/internal/probe"
)

func TestProbeClassification(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   probe.Result
	}{
		{200, probe.Present},
		{206, probe.Present},
		{404, probe.Absent},
		{500, probe.Failed},
		{503, probe.Failed},
		{429, probe.Failed},
		{403, probe.Refused},
		{400, probe.Refused},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodHead {
				t.Errorf("method = %s, want HEAD", r.Method)
			}
			if r.URL.Path != "/sha256/abc" {
				t.Errorf("path = %q", r.URL.Path)
			}
			w.WriteHeader(tc.status)
		}))
		m := New("m", srv.URL+"/sha256/", 1)
		if got := m.Probe(context.Background(), srv.Client(), "abc"); got != tc.want {
			t.Errorf("status %d: result = %v, want %v", tc.status, got, tc.want)
		}
		srv.Close()
	}
}

func TestProbeNetworkErrorIsFailed(t *testing.T) {
	m := New("m", "http://127.0.0.1:1/sha256/", 1)
	if got := m.Probe(context.Background(), &http.Client{}, "abc"); got != probe.Failed {
		t.Fatalf("result = %v, want failed", got)
	}
}

func TestURLIsBlobBasePlusHex(t *testing.T) {
	m := New("m", "https://bucket.example/registry/sha256/", 1)
	if got := m.URL("deadbeef"); got != "https://bucket.example/registry/sha256/deadbeef" {
		t.Errorf("URL = %q", got)
	}
}

func TestCheckTreatsAnyResponseAsReachable(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   bool
	}{
		{200, true},
		{403, true},
		{404, true},
		{500, false},
		{503, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodHead {
				t.Errorf("health check method = %s, want HEAD", r.Method)
			}
			w.WriteHeader(tc.status)
		}))
		m := New("m", srv.URL+"/sha256/", 1)
		if got := m.Check(context.Background(), srv.Client()); got != tc.want {
			t.Errorf("status %d: Check = %v, want %v", tc.status, got, tc.want)
		}
		srv.Close()
	}
}
