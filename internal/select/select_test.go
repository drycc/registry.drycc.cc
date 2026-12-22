package selection

import (
	"fmt"
	"testing"
)

func TestPickStable(t *testing.T) {
	members := []Member{{Name: "a", Weight: 60}, {Name: "b", Weight: 40}}
	first, ok := Pick(members, "203.0.113.7")
	if !ok {
		t.Fatal("expected a member")
	}
	for i := 0; i < 100; i++ {
		got, _ := Pick(members, "203.0.113.7")
		if got != first {
			t.Fatalf("selection changed between calls: %v vs %v", got, first)
		}
	}
}

func TestPickEmpty(t *testing.T) {
	if _, ok := Pick(nil, "203.0.113.1"); ok {
		t.Fatal("empty list must yield no member")
	}
	if len(Ordered(nil, "203.0.113.1")) != 0 {
		t.Fatal("empty list must order to empty")
	}
}

func TestPickWeights(t *testing.T) {
	members := []Member{{Name: "a", Weight: 60}, {Name: "b", Weight: 40}}
	counts := map[string]int{}
	const n = 200
	for i := 0; i < n; i++ {
		ip := fmt.Sprintf("198.51.100.%d", i%256)
		m, ok := Pick(members, ip)
		if !ok {
			t.Fatal("expected a member")
		}
		counts[m.Name]++
	}
	shareA := float64(counts["a"]) / n
	if shareA < 0.5 || shareA > 0.7 {
		t.Fatalf("60/40 split not honoured within 10%%: a=%d b=%d", counts["a"], counts["b"])
	}
}

func TestPickRemovingMemberRemapsOnlyItsClients(t *testing.T) {
	three := []Member{{Name: "a", Weight: 50}, {Name: "b", Weight: 50}, {Name: "c", Weight: 50}}
	two := []Member{{Name: "a", Weight: 50}, {Name: "b", Weight: 50}}
	for i := 0; i < 500; i++ {
		key := fmt.Sprintf("203.0.113.%d.%d", i/256, i%256)
		before, _ := Pick(three, key)
		after, _ := Pick(two, key)
		if before.Name != "c" && before != after {
			t.Fatalf("key %s moved from %s to %s although its member stayed", key, before.Name, after.Name)
		}
		if before.Name == "c" && after.Name != "a" && after.Name != "b" {
			t.Fatalf("key %s did not move to a surviving member", key)
		}
	}
}

func TestOrderedPutsPickFirst(t *testing.T) {
	members := []Member{{Name: "a", Weight: 70}, {Name: "b", Weight: 30}, {Name: "c", Weight: 10}}
	ordered := Ordered(members, "203.0.113.9")
	best, _ := Pick(members, "203.0.113.9")
	if len(ordered) != 3 || ordered[0] != best {
		t.Fatalf("ordered[0]=%v, pick=%v", ordered[0], best)
	}
}
