// Package conflict finds overlapping address ranges between routing owners.
package conflict

import (
	"net/netip"
	"sort"
)

// Owned is a prefix claimed by someone (a profile, a routing table, an
// interface address).
type Owned struct {
	Owner  string       `json:"owner"`
	Prefix netip.Prefix `json:"prefix"`
	// What describes the claim, e.g. "overlay", "route", "address".
	What string `json:"what"`
}

// Overlap is two claims on intersecting ranges by different owners.
type Overlap struct {
	A, B Owned
}

// Overlaps reports whether two prefixes share any address.
func Overlaps(a, b netip.Prefix) bool {
	if a.Addr().Is4() != b.Addr().Is4() {
		return false
	}
	return a.Overlaps(b)
}

// Find returns every overlap between claims with different owners. Default
// routes (/0) are ignored: everything overlaps them, and which default wins
// is a policy question, not a conflict.
func Find(claims []Owned) []Overlap {
	var out []Overlap
	for i := range claims {
		for j := i + 1; j < len(claims); j++ {
			a, b := claims[i], claims[j]
			if a.Owner == b.Owner || a.Prefix.Bits() == 0 || b.Prefix.Bits() == 0 {
				continue
			}
			if Overlaps(a.Prefix, b.Prefix) {
				out = append(out, Overlap{A: a, B: b})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].A.Owner != out[j].A.Owner {
			return out[i].A.Owner < out[j].A.Owner
		}
		return out[i].A.Prefix.String() < out[j].A.Prefix.String()
	})
	return out
}

// Against returns the claims that overlap p.
func Against(p netip.Prefix, claims []Owned) []Owned {
	var out []Owned
	for _, c := range claims {
		if c.Prefix.Bits() != 0 && Overlaps(p, c.Prefix) {
			out = append(out, c)
		}
	}
	return out
}
