package obs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTraceIDFromBearer(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/v2/", nil)
	want := "0123456789abcdef0123456789abcdef"
	r.Header.Set("Authorization", "Bearer "+want)
	if got := TraceID(r); got != want {
		t.Errorf("TraceID = %q, want the bearer value", got)
	}
}

func TestTraceIDFromTraceparent(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/v2/", nil)
	want := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	r.Header.Set("Traceparent", "00-"+want+"-bbbbbbbbbbbbbbbb-01")
	if got := TraceID(r); got != want {
		t.Errorf("TraceID = %q, want the traceparent id", got)
	}
}

func TestTraceIDGenerated(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/v2/", nil)
	r.Header.Set("Authorization", "Bearer registry-token-not-hex")
	first := TraceID(r)
	second := TraceID(r)
	if len(first) != 32 {
		t.Fatalf("generated id = %q", first)
	}
	if first == second {
		t.Fatal("each request must get its own generated id")
	}
}

func TestTraceIDFromContext(t *testing.T) {
	ctx := WithTraceID(context.Background(), "cccccccccccccccccccccccccccccccc")
	r := httptest.NewRequest(http.MethodGet, "/v2/", nil).WithContext(ctx)
	if got := TraceID(r); got != "cccccccccccccccccccccccccccccccc" {
		t.Errorf("TraceID = %q", got)
	}
}
