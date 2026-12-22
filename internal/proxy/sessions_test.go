package proxy

import (
	"testing"
	"time"
)

func TestSessionsExpire(t *testing.T) {
	now := time.Unix(1000, 0)
	s := NewSessions(30 * time.Minute)
	s.now = func() time.Time { return now }

	id, err := s.Add("drycc/app", "https://origin/v2/drycc/app/blobs/uploads/u1?_state=x")
	if err != nil {
		t.Fatal(err)
	}
	sess, ok := s.Get(id)
	if !ok || sess.Repo != "drycc/app" {
		t.Fatalf("session not found: %v", sess)
	}

	// Use extends the expiry.
	now = now.Add(20 * time.Minute)
	if _, ok := s.Get(id); !ok {
		t.Fatal("session expired before its idle TTL")
	}
	now = now.Add(20 * time.Minute)
	if _, ok := s.Get(id); !ok {
		t.Fatal("session expired although it was used 20 minutes ago")
	}

	now = now.Add(31 * time.Minute)
	if _, ok := s.Get(id); ok {
		t.Fatal("session survived past its idle TTL")
	}
	if s.Len() != 0 {
		t.Fatalf("expired session left in the table: %d", s.Len())
	}
}

func TestSweepRemovesOnlyExpired(t *testing.T) {
	now := time.Unix(1000, 0)
	s := NewSessions(time.Minute)
	s.now = func() time.Time { return now }
	first, _ := s.Add("drycc/a", "https://origin/1")
	now = now.Add(30 * time.Second)
	second, _ := s.Add("drycc/b", "https://origin/2")

	now = now.Add(40 * time.Second) // first is 70s old, second is 40s old
	if got := s.Sweep(); got != 1 {
		t.Fatalf("Sweep removed %d, want 1", got)
	}
	if _, ok := s.Get(first); ok {
		t.Error("first session should be gone")
	}
	if _, ok := s.Get(second); !ok {
		t.Error("second session should survive")
	}
}

func TestSessionIDsAreDistinct(t *testing.T) {
	s := NewSessions(time.Minute)
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		id, err := s.Add("drycc/a", "https://origin/1")
		if err != nil {
			t.Fatal(err)
		}
		if len(id) != 32 {
			t.Fatalf("id %q is not 32 hex characters", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
}
