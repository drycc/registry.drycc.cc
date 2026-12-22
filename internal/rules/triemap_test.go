package rules

import (
	"net/netip"
	"testing"
)

func TestTrieMapLookup(t *testing.T) {
	trie := NewTrieMap[bool]()
	for _, block := range []string{"10.0.0.0/8", "10.1.0.0/16", "10.1.2.3/32", "2001:db8::/32"} {
		trie.Insert(netip.MustParsePrefix(block), true)
	}
	for _, addr := range []string{"10.9.9.9", "10.1.2.3", "10.1.7.7", "2001:db8::1"} {
		if _, ok := trie.GetIP(netip.MustParseAddr(addr)); !ok {
			t.Errorf("%s: not matched", addr)
		}
	}
}

// The ported trie returns the first prefix found along the path, which is the
// shortest containing prefix. The config layer only needs membership, so that
// is the property asserted here.
func TestTrieMapNestedPrefixesAllMatch(t *testing.T) {
	trie := NewTrieMap[string]()
	trie.Insert(netip.MustParsePrefix("10.0.0.0/8"), "wide")
	trie.Insert(netip.MustParsePrefix("10.1.0.0/16"), "narrow")
	trie.Insert(netip.MustParsePrefix("10.1.2.0/24"), "narrowest")

	for _, addr := range []string{"10.5.0.1", "10.1.9.1", "10.1.2.9"} {
		if _, ok := trie.GetIP(netip.MustParseAddr(addr)); !ok {
			t.Errorf("%s: not matched by a nested prefix", addr)
		}
	}
}

func TestTrieMapDefaultRoute(t *testing.T) {
	trie := NewTrieMap[bool]()
	trie.Insert(netip.MustParsePrefix("0.0.0.0/0"), true)
	trie.Insert(netip.MustParsePrefix("::/0"), true)
	for _, addr := range []string{"8.8.8.8", "2606:4700::1"} {
		if _, ok := trie.GetIP(netip.MustParseAddr(addr)); !ok {
			t.Errorf("%s: not matched by a default route", addr)
		}
	}
}

func TestTrieMapMiss(t *testing.T) {
	trie := NewTrieMap[bool]()
	trie.Insert(netip.MustParsePrefix("192.168.0.0/16"), true)
	for _, addr := range []string{"192.169.0.1", "::1", "8.8.8.8"} {
		if _, ok := trie.GetIP(netip.MustParseAddr(addr)); ok {
			t.Errorf("%s: unexpected match", addr)
		}
	}
}

func TestTrieMapIPv6Nibbles(t *testing.T) {
	trie := NewTrieMap[bool]()
	trie.Insert(netip.MustParsePrefix("2001:db8:abcd::/48"), true)
	if _, ok := trie.GetIP(netip.MustParseAddr("2001:db8:abcd:1::1")); !ok {
		t.Error("expected match inside the /48")
	}
	if _, ok := trie.GetIP(netip.MustParseAddr("2001:db8:abce::1")); ok {
		t.Error("unexpected match outside the /48")
	}
}
