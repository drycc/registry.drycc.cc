// Package rules compiles ordered routing rules into a decision function.
package rules

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
)

// GeoLocator is the database handle the geoip and asn matchers consult.
// A nil locator makes both conditions not match, which is what a missing
// database must do: the rules fall through to MATCH.
type GeoLocator interface {
	Country(ip netip.Addr) (country, region string, ok bool)
	ASN(ip netip.Addr) (uint32, bool)
}

// Rule is one compiled rule. The zero value matches everything, which is what
// the MATCH entry compiles to.
type Rule struct {
	// Index is the position in the configuration file, reported by Explain.
	Index int
	// Target is the group name, or TargetOrigin.
	Target string
	// All is true for the MATCH entry.
	All bool
	// RepoPrefix matches the repository path as the client sends it.
	RepoPrefix string
	// Countries holds uppercase country or region codes.
	Countries map[string]struct{}
	// ASNs holds autonomous system numbers.
	ASNs map[uint32]struct{}
	// CIDRs is a radix trie of client address blocks.
	CIDRs *TrieMap[bool]
}

// TargetOrigin is the target name that sends traffic straight to the origin.
const TargetOrigin = "origin"

// RuleID formats the identifier reported for a matched rule.
func RuleID(index int) string { return fmt.Sprintf("rules[%d]", index) }

// Set is the compiled rule list. The last rule is always MATCH, so Match never
// fails to return a target.
type Set struct {
	rules []Rule
	geo   GeoLocator
}

// New validates and compiles the rule list. The last rule must be MATCH.
func New(list []Rule, geo GeoLocator) (*Set, error) {
	if len(list) == 0 {
		return nil, fmt.Errorf("no rules configured")
	}
	for i, r := range list {
		if r.All && i != len(list)-1 {
			return nil, fmt.Errorf("rules[%d]: MATCH must be the last rule", i)
		}
	}
	if !list[len(list)-1].All {
		return nil, fmt.Errorf("rules[%d]: last rule must be MATCH", len(list)-1)
	}
	return &Set{rules: list, geo: geo}, nil
}

// Len reports the number of compiled rules.
func (s *Set) Len() int { return len(s.rules) }

// Match walks the rules in order and returns the first target that matches.
// The country and ASN databases are each consulted at most once per call.
func (s *Set) Match(ctx context.Context, ip netip.Addr, repo string) (target, ruleID string) {
	var (
		country, region string
		countryDone     bool
		asn             uint32
		asnDone         bool
	)
	for _, r := range s.rules {
		if r.All {
			return r.Target, RuleID(r.Index)
		}
		if r.RepoPrefix != "" && !strings.HasPrefix(repo, r.RepoPrefix) {
			continue
		}
		if len(r.Countries) > 0 {
			if !countryDone {
				if s.geo != nil {
					country, region, _ = s.geo.Country(ip)
				}
				countryDone = true
			}
			if !contains(r.Countries, country) && !contains(r.Countries, region) {
				continue
			}
		}
		if len(r.ASNs) > 0 {
			if !asnDone {
				if s.geo != nil {
					asn, _ = s.geo.ASN(ip)
				}
				asnDone = true
			}
			if _, ok := r.ASNs[asn]; !ok {
				continue
			}
		}
		if r.CIDRs != nil {
			if _, ok := r.CIDRs.GetIP(ip); !ok {
				continue
			}
		}
		return r.Target, RuleID(r.Index)
	}
	// Unreachable for a compiled set; New guarantees a trailing MATCH.
	return "", ""
}

func contains(set map[string]struct{}, v string) bool {
	if v == "" {
		return false
	}
	_, ok := set[v]
	return ok
}
