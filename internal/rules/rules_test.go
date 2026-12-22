package rules

import (
	"context"
	"net/netip"
	"strings"
	"testing"
)

type stubGeo struct {
	countries map[string]string // ip -> country
	asns      map[string]uint32
}

func (g stubGeo) Country(ip netip.Addr) (string, string, bool) {
	c, ok := g.countries[ip.String()]
	return c, "", ok
}

func (g stubGeo) ASN(ip netip.Addr) (uint32, bool) {
	a, ok := g.asns[ip.String()]
	return a, ok
}

func mustPrefixes(t *testing.T, blocks ...string) *TrieMap[bool] {
	t.Helper()
	trie := NewTrieMap[bool]()
	for _, b := range blocks {
		p, err := netip.ParsePrefix(b)
		if err != nil {
			t.Fatalf("bad prefix %q: %v", b, err)
		}
		trie.Insert(p, true)
	}
	return trie
}

func testSet(t *testing.T, geo GeoLocator) *Set {
	t.Helper()
	set, err := New([]Rule{
		{
			Index:  0,
			Target: TargetOrigin,
			CIDRs:  mustPrefixes(t, "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"),
		},
		{
			Index:     1,
			Target:    "domestic",
			Countries: map[string]struct{}{"CN": {}},
		},
		{
			Index:  2,
			Target: "overseas",
			All:    true,
		},
	}, geo)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	return set
}

func TestMatchTable(t *testing.T) {
	geo := stubGeo{countries: map[string]string{"203.0.113.1": "CN", "198.51.100.1": "HK"}}
	set := testSet(t, geo)

	for _, tc := range []struct {
		name  string
		ip    string
		repo  string
		group string
	}{
		{"CN address", "203.0.113.1", "drycc/controller", "domestic"},
		{"HK address", "198.51.100.1", "drycc/controller", "overseas"},
		{"private address", "10.0.0.5", "drycc/controller", "origin"},
		{"no rule matches", "192.0.2.9", "drycc/controller", "overseas"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group, ruleID := set.Match(context.Background(), netip.MustParseAddr(tc.ip), tc.repo)
			if group != tc.group {
				t.Fatalf("group = %q, want %q (rule %s)", group, tc.group, ruleID)
			}
		})
	}
}

func TestMatchWithMissingGeoDatabase(t *testing.T) {
	set := testSet(t, nil)
	group, ruleID := set.Match(context.Background(), netip.MustParseAddr("203.0.113.1"), "drycc/controller")
	if group != "overseas" {
		t.Fatalf("group = %q (rule %s), want overseas", group, ruleID)
	}
	if ruleID != "rules[2]" {
		t.Fatalf("ruleID = %q, want rules[2]", ruleID)
	}
}

func TestMatchRepoPrefix(t *testing.T) {
	set, err := New([]Rule{
		{Index: 0, Target: "origin", RepoPrefix: "drycc/charts/"},
		{Index: 1, Target: "overseas", All: true},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if group, _ := set.Match(context.Background(), netip.Addr{}, "drycc/charts/workflow"); group != "origin" {
		t.Fatalf("chart repository matched %q, want origin", group)
	}
	if group, _ := set.Match(context.Background(), netip.Addr{}, "drycc/controller"); group != "overseas" {
		t.Fatalf("other repository matched %q, want overseas", group)
	}
}

func TestMatchASN(t *testing.T) {
	geo := stubGeo{asns: map[string]uint32{"203.0.113.5": 45102}}
	set, err := New([]Rule{
		{Index: 0, Target: "domestic", ASNs: map[uint32]struct{}{45102: {}}},
		{Index: 1, Target: "overseas", All: true},
	}, geo)
	if err != nil {
		t.Fatal(err)
	}
	if group, _ := set.Match(context.Background(), netip.MustParseAddr("203.0.113.5"), "drycc/controller"); group != "domestic" {
		t.Fatalf("group = %q, want domestic", group)
	}
	if group, _ := set.Match(context.Background(), netip.MustParseAddr("203.0.113.6"), "drycc/controller"); group != "overseas" {
		t.Fatalf("group = %q, want overseas", group)
	}
}

func TestMatchLooksUpEachDatabaseOnce(t *testing.T) {
	geo := &countingGeo{}
	set, err := New([]Rule{
		{Index: 0, Target: "domestic", Countries: map[string]struct{}{"CN": {}}},
		{Index: 1, Target: "domestic", Countries: map[string]struct{}{"HK": {}}},
		{Index: 2, Target: "overseas", All: true},
	}, geo)
	if err != nil {
		t.Fatal(err)
	}
	set.Match(context.Background(), netip.MustParseAddr("203.0.113.5"), "drycc/controller")
	if geo.countryCalls != 1 || geo.asnCalls != 0 {
		t.Fatalf("country calls = %d, asn calls = %d; want 1 and 0", geo.countryCalls, geo.asnCalls)
	}
}

type countingGeo struct {
	countryCalls, asnCalls int
}

func (g *countingGeo) Country(netip.Addr) (string, string, bool) {
	g.countryCalls++
	return "US", "", true
}

func (g *countingGeo) ASN(netip.Addr) (uint32, bool) {
	g.asnCalls++
	return 0, false
}

func TestNewRejectsMissingTrailingMatch(t *testing.T) {
	_, err := New([]Rule{{Index: 0, Target: "overseas", Countries: map[string]struct{}{"CN": {}}}}, nil)
	if err == nil || !strings.Contains(err.Error(), "rules[0]") {
		t.Fatalf("error = %v, want it to name rules[0]", err)
	}
}

func TestNewRejectsEarlyMatch(t *testing.T) {
	_, err := New([]Rule{{Index: 0, All: true, Target: "origin"}, {Index: 1, All: true, Target: "overseas"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "rules[0]") {
		t.Fatalf("error = %v, want it to name rules[0]", err)
	}
}
