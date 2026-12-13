// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// routing.go — R4 target selection (plan M6 §4.1; plan M7 §4.1, D0):
// which idle agent a work-ready task wakes.
//
// Two policies, selected by Config.Routing:
//
//	rr         — round-robin over all idle agents (the M6 behavior; an
//	             unconfigured or `rr` deployment stays byte-identical)
//	capability — when the task has labels and at least one idle agent's
//	             capability set intersects them, round-robin over just the
//	             intersecting agents (recorded route=capability); otherwise
//	             fall back to rr over all idle (recorded route=rr)
//
// Availability over specialization: a task must never stall waiting for a
// specialist that does not exist — no intersection ⇒ all idle agents are
// candidates (plan M7 §4.1 "no caps ⇒ RR byte-identical" applies the same way:
// caps set but never intersecting behaves exactly like no caps).
//
// The core is pure set arithmetic (model.CapabilityIntersection) —
// deterministic by default, no LLM (plan M7 §2.3).
package dispatcher

import (
	"github.com/Greg-GB/liaisely/internal/model"
)

// R4 routing policies (Config.Routing).
const (
	RouteRR         = "rr"
	RouteCapability = "capability"
)

// routeDetail is the delivery-log detail fragment that records which
// policy made the pick (plan M7 §4.1: "which policy picked is auditable").
func routeDetail(route string) string { return "route=" + route }

// candidatesFor returns the R4 candidate set and the route policy that
// produced it. idle must be sorted; both the fallback and the intersection
// preserve that order, so candidates stay sorted and index-stable against
// the per-board rr pointer. labels is the task's label set; caps maps
// agent name → capability set (only idle agents are read, so the map may
// cover the whole roster).
func candidatesFor(policy string, idle []string, labels []string, caps map[string][]string) (cand []string, route string) {
	cand = idle
	route = RouteRR
	if policy == RouteCapability && len(labels) > 0 {
		var inter []string
		for _, name := range idle {
			if model.CapabilityIntersection(caps[name], labels) > 0 {
				inter = append(inter, name)
			}
		}
		if len(inter) > 0 {
			cand, route = inter, RouteCapability
		}
	}
	return cand, route
}
