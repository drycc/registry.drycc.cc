// Package select implements weighted rendezvous selection of group members.
package selection

import (
	"hash/fnv"
	"math"
	"sort"
)

// Member is a candidate with a positive weight.
type Member struct {
	Name   string
	Weight float64
}

// Pick returns the highest-scoring member for key, or false when members is empty.
func Pick(members []Member, key string) (Member, bool) {
	best, found := Member{}, false
	bestScore := math.Inf(-1)
	for _, m := range members {
		if m.Weight <= 0 {
			continue
		}
		s := score(key, m)
		if !found || s > bestScore {
			best, bestScore, found = m, s, true
		}
	}
	return best, found
}

// Ordered returns the members ordered by descending score for key.
// Ties are broken by name so the order is stable.
func Ordered(members []Member, key string) []Member {
	type scored struct {
		m Member
		s float64
	}
	items := make([]scored, 0, len(members))
	for _, m := range members {
		if m.Weight <= 0 {
			continue
		}
		items = append(items, scored{m: m, s: score(key, m)})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].s != items[j].s {
			return items[i].s > items[j].s
		}
		return items[i].m.Name < items[j].m.Name
	})
	out := make([]Member, len(items))
	for i, it := range items {
		out[i] = it.m
	}
	return out
}

// fmix64 is the MurmurHash3 64-bit finalizer; it spreads the low-entropy tail
// of FNV over all 64 bits.
func fmix64(k uint64) uint64 {
	k ^= k >> 33
	k *= 0xff51afd7ed558ccd
	k ^= k >> 33
	k *= 0xc4ceb9fe1a85ec53
	k ^= k >> 33
	return k
}

// score is weight / -ln(u) where u is the hash of key||member name scaled to
// (0, 1]. A zero hash is treated as the smallest positive value.
func score(key string, m Member) float64 {
	h := fnv.New64a()
	h.Write([]byte(key))
	h.Write([]byte{0})
	h.Write([]byte(m.Name))
	// FNV alone leaves the final byte's influence in the low bits, so
	// neighbouring names and keys share almost the same score; mix the sum.
	sum := fmix64(h.Sum64())
	u := (float64(sum>>11) + 1) / (1<<53 + 2)
	return m.Weight / -math.Log(u)
}
