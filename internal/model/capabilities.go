// SPDX-License-Identifier: AGPL-3.0-only

// capabilities.go — capability-set normalization (plan M7 §4.1, D0).
//
// Capabilities are free-form operator-registered tokens (e.g. "go",
// "review") that match task labels for routing and triage. They are
// configuration data, not law: the engine never enforces them. The one
// invariant is canonical form, so " Go " and "go" cannot be two
// capabilities — NormalizeCapabilities is the single entry point
// (API face and CLI local mode both go through it).
package model

import (
	"fmt"
	"strings"
)

const (
	// MaxCapabilities bounds one agent's set (cardinality hygiene: the
	// sets ride in `who` responses and routing intersections).
	MaxCapabilities = 32
	// MaxCapabilityLen bounds one token.
	MaxCapabilityLen = 64
)

// NormalizeCapabilities trims, lowercases, deduplicates (first
// occurrence wins) and validates the set — so " Go " and "go" cannot be
// two capabilities. It returns an error on an empty token (a bare "," in a
// CLI list is a user typo, not an empty set) and enforces the bounds. The
// returned slice is in input order (stability for display). Task labels
// are NOT normalized: they are authored content, and matching is exact on
// the normalized capability side.
func NormalizeCapabilities(raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, c := range raw {
		c = strings.ToLower(strings.TrimSpace(c))
		if c == "" {
			return nil, fmt.Errorf("empty capability")
		}
		if len(c) > MaxCapabilityLen {
			return nil, fmt.Errorf("capability %q exceeds %d characters", c, MaxCapabilityLen)
		}
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
		if len(out) > MaxCapabilities {
			return nil, fmt.Errorf("more than %d capabilities", MaxCapabilities)
		}
	}
	return out, nil
}

// CapabilityIntersection reports the size of the intersection of two
// capability/label sets (order-insensitive, multiplicity-free). It is the
// whole of the routing and triage scoring arithmetic: no heuristics
// (plan M7 §2.3).
func CapabilityIntersection(a, b []string) int {
	ab := make(map[string]struct{}, len(a))
	for _, x := range a {
		ab[x] = struct{}{}
	}
	seen := make(map[string]struct{}, len(b))
	n := 0
	for _, y := range b {
		if _, dup := seen[y]; dup {
			continue
		}
		seen[y] = struct{}{}
		if _, ok := ab[y]; ok {
			n++
		}
	}
	return n
}
