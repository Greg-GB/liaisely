// SPDX-License-Identifier: AGPL-3.0-only

// roles.go — workflow role normalization (LIA-441).
//
// Roles are law, capabilities are data: the engine ENFORCES "the
// reviewer must carry the reviewer role" (the patch-time law and the
// review-routing reflex), so a typo'd role token is not "no data" — it
// is a bug that would silently break review routing with no error
// anywhere. The vocabulary therefore fails CLOSED: an unknown token is
// a named refusal at write time, before anything can depend on it
// (a free-form capability fails open — it scores zero, nothing breaks).
package model

import (
	"fmt"
)

const (
	// RoleDeveloper — the worker role. Carried for completeness; the
	// engine enforces no gate on it (claim gating is out of scope, the
	// design spike §4: roles gate review, not work).
	RoleDeveloper = "developer"
	// RoleReviewer — the review qualification: carrying it is the
	// positive half of the reviewer law (the negative half, "no
	// self-review", is LIA-7's identity guard and stays orthogonal).
	RoleReviewer = "reviewer"
)

// RoleVocabulary is the closed role set. A token outside it is a
// refusal, not a default.
var RoleVocabulary = map[string]bool{
	RoleDeveloper: true,
	RoleReviewer:  true,
}

// NormalizeRoles trims, lowercases, deduplicates and validates the role
// set against RoleVocabulary. Input hygiene reuses the capabilities
// entry point (NormalizeCapabilities), so roles and capabilities cannot
// drift apart on input discipline; the vocabulary check is the role
// half. The returned slice is in input order (stability for display).
func NormalizeRoles(raw []string) ([]string, error) {
	norm, err := NormalizeCapabilities(raw)
	if err != nil {
		return nil, fmt.Errorf("role: %w", err)
	}
	out := make([]string, 0, len(norm))
	for _, r := range norm {
		if !RoleVocabulary[r] {
			return nil, fmt.Errorf("unknown role %q (the vocabulary is fixed: developer, reviewer)", r)
		}
		out = append(out, r)
	}
	return out, nil
}
