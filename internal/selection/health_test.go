package selection

import "testing"

func TestHealthThresholds(t *testing.T) {
	h := NewHealth(3, 2)
	if !h.Healthy("a") {
		t.Fatal("unknown member must count as healthy")
	}
	h.Observe("a", false)
	h.Observe("a", false)
	if !h.Healthy("a") {
		t.Fatal("member removed before the failure threshold")
	}
	h.Observe("a", false)
	if h.Healthy("a") {
		t.Fatal("member still healthy after three failures")
	}
	// One success is not enough to restore.
	h.Observe("a", true)
	if h.Healthy("a") {
		t.Fatal("member restored before the recovery threshold")
	}
	h.Observe("a", true)
	if !h.Healthy("a") {
		t.Fatal("member not restored after two successes")
	}
}

func TestHealthSuccessResetsFailureCount(t *testing.T) {
	h := NewHealth(2, 1)
	h.Observe("a", false)
	h.Observe("a", true)
	h.Observe("a", false)
	if !h.Healthy("a") {
		t.Fatal("a success between failures must reset the counter")
	}
}

func TestHealthMembersAreIndependent(t *testing.T) {
	h := NewHealth(1, 1)
	h.Observe("a", false)
	if h.Healthy("a") {
		t.Fatal("a should be unhealthy")
	}
	if !h.Healthy("b") {
		t.Fatal("b should be unaffected")
	}
}
