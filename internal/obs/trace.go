package obs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
)

type traceKey struct{}

// TraceID returns the trace id for a request. Precedence: a 32-hex bearer
// value, then the traceparent parent id, then a generated id.
func TraceID(r *http.Request) string {
	if id, ok := bearerTraceID(r.Header.Get("Authorization")); ok {
		return id
	}
	if id, ok := traceparentID(r.Header.Get("Traceparent")); ok {
		return id
	}
	if id, ok := TraceIDFrom(r.Context()); ok {
		return id
	}
	return NewTraceID()
}

// NewTraceID returns a random 32-hex identifier.
func NewTraceID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// A missing trace id must never fail a request; fall back to zeros.
		return strings.Repeat("0", 32)
	}
	return hex.EncodeToString(b[:])
}

// WithTraceID stores a trace id on the context.
func WithTraceID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, traceKey{}, id)
}

// TraceIDFrom reads the trace id stored on a context.
func TraceIDFrom(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(traceKey{}).(string)
	return id, ok && id != ""
}

func bearerTraceID(auth string) (string, bool) {
	const prefix = "Bearer "
	if len(auth) <= len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return "", false
	}
	return isHex32(auth[len(prefix):])
}

func traceparentID(header string) (string, bool) {
	// version-traceid-spanid-flags
	parts := strings.Split(header, "-")
	if len(parts) < 3 {
		return "", false
	}
	return isHex32(parts[1])
}

func isHex32(s string) (string, bool) {
	if len(s) != 32 {
		return "", false
	}
	for _, c := range s {
		isDigit := c >= '0' && c <= '9'
		isLowerHex := c >= 'a' && c <= 'f'
		if !isDigit && !isLowerHex {
			return "", false
		}
	}
	return s, true
}
