// Package proxy implements the streamed write path: upload sessions and
// response forwarding to the origin.
package proxy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/drycc/distribution/internal/origin"
)

// SessionTTL is how long an upload session lives without use.
const SessionTTL = 30 * time.Minute

// Session maps a local upload identifier to the origin session URL.
type Session struct {
	ID        string
	Repo      string
	OriginURL string
	ExpiresAt time.Time
}

// Sessions is the in-memory upload session table. Losing it on restart is
// acceptable: the client retries.
type Sessions struct {
	mu  sync.Mutex
	m   map[string]*Session
	ttl time.Duration
	now func() time.Time
}

// NewSessions returns an empty session table with the given TTL.
func NewSessions(ttl time.Duration) *Sessions {
	return &Sessions{m: make(map[string]*Session), ttl: ttl, now: time.Now}
}

// Add records a new session and returns its local identifier.
func (s *Sessions) Add(repo, originURL string) (string, error) {
	id, err := newID()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.m[id] = &Session{ID: id, Repo: repo, OriginURL: originURL, ExpiresAt: now.Add(s.ttl)}
	return id, nil
}

// Get returns the session and extends its expiry. Expired sessions are removed.
func (s *Sessions) Get(id string) (*Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.m[id]
	if !ok {
		return nil, false
	}
	now := s.now()
	if now.After(sess.ExpiresAt) {
		delete(s.m, id)
		return nil, false
	}
	sess.ExpiresAt = now.Add(s.ttl)
	copy := *sess
	return &copy, true
}

// SetOrigin replaces the origin URL of a live session after the origin rotated
// its session state.
func (s *Sessions) SetOrigin(id, originURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess, ok := s.m[id]; ok {
		sess.OriginURL = originURL
	}
}

// Delete removes a session after the origin completed the upload.
func (s *Sessions) Delete(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, id)
}

// Sweep removes expired sessions and returns how many were removed.
func (s *Sessions) Sweep() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	removed := 0
	for id, sess := range s.m {
		if now.After(sess.ExpiresAt) {
			delete(s.m, id)
			removed++
		}
	}
	return removed
}

// Len reports the number of live sessions.
func (s *Sessions) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// Run sweeps expired sessions until ctx is done.
func (s *Sessions) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.Sweep()
		}
	}
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", errors.Join(errors.New("generate upload session id"), err)
	}
	return hex.EncodeToString(b[:]), nil
}

// CopyResponse writes the origin response to the client. mutate may adjust the
// response headers before they are sent.
func CopyResponse(w http.ResponseWriter, resp *http.Response, mutate func(http.Header)) error {
	defer func() { _ = resp.Body.Close() }()
	origin.CopyResponseHeaders(w.Header(), resp.Header)
	if mutate != nil {
		mutate(w.Header())
	}
	w.WriteHeader(resp.StatusCode)
	if resp.Body == nil {
		return nil
	}
	_, err := io.Copy(w, resp.Body)
	return err
}
