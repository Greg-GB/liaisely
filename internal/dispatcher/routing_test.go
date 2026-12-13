// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// routing_test.go — R4 target selection (plan M7 §4.1, D0): the
// capability/rr policy matrix, incl. the M6 byte-identity fallbacks.
package dispatcher

import (
	"reflect"
	"testing"
)

func TestCandidatesFor_Matrix(t *testing.T) {
	idle := []string{"a1", "a2", "a3"} // sorted, as onReadyEntry produces it
	caps := map[string][]string{
		"a1": {"go"},
		"a2": {"go", "verify"},
		// a3: no capabilities
	}
	cases := []struct {
		name      string
		policy    string
		labels    []string
		caps      map[string][]string
		wantCand  []string
		wantRoute string
	}{
		{
			name:      "rr policy is always all idle",
			policy:    RouteRR,
			labels:    []string{"go"},
			caps:      caps,
			wantCand:  idle,
			wantRoute: RouteRR,
		},
		{
			name:      "capability policy, no labels, all idle",
			policy:    RouteCapability,
			labels:    nil,
			caps:      caps,
			wantCand:  idle,
			wantRoute: RouteRR,
		},
		{
			name:      "capability policy, labels, no caps anywhere: M6 byte-identity",
			policy:    RouteCapability,
			labels:    []string{"go"},
			caps:      map[string][]string{},
			wantCand:  nil, // (unused; see body)
			wantRoute: RouteRR,
		},
		{
			name:      "capability policy, labels + caps with intersection: only intersecting",
			policy:    RouteCapability,
			labels:    []string{"go", "verify"},
			caps:      caps,
			wantCand:  []string{"a1", "a2"},
			wantRoute: RouteCapability,
		},
		{
			name:      "capability policy, labels + caps, no intersection: all idle",
			policy:    RouteCapability,
			labels:    []string{"python"},
			caps:      caps,
			wantCand:  idle,
			wantRoute: RouteRR,
		},
		{
			name:      "capability policy, single-label match",
			policy:    RouteCapability,
			labels:    []string{"verify"},
			caps:      caps,
			wantCand:  []string{"a2"},
			wantRoute: RouteCapability,
		},
	}
	for _, tc := range cases {
		cand, route := candidatesFor(tc.policy, idle, tc.labels, tc.caps)
		if route != tc.wantRoute {
			t.Errorf("%s: route = %q, want %q", tc.name, route, tc.wantRoute)
		}
		if tc.name == "capability policy, labels, no caps anywhere: M6 byte-identity" {
			if !reflect.DeepEqual(cand, idle) {
				t.Errorf("%s: candidates = %v, want %v", tc.name, cand, idle)
			}
			continue
		}
		if !reflect.DeepEqual(cand, tc.wantCand) {
			t.Errorf("%s: candidates = %v, want %v", tc.name, cand, tc.wantCand)
		}
	}
}

// TestCandidatesFor_CandidateOrderIsStable checks the intersection keeps
// the sorted-idle order, so the rr pointer indexes into a stable set.
func TestCandidatesFor_CandidateOrderIsStable(t *testing.T) {
	// idle is sorted; caps map iteration must not leak into candidate order.
	idle := []string{"alpha", "beta", "gamma", "delta"}
	caps := map[string][]string{
		"delta": {"x"},
		"alpha": {"x"},
		"gamma": {"x"},
	}
	cand, route := candidatesFor(RouteCapability, idle, []string{"x"}, caps)
	want := []string{"alpha", "gamma", "delta"}
	if route != RouteCapability || !reflect.DeepEqual(cand, want) {
		t.Fatalf("candidates = %v (route %s), want %v (route capability)", cand, route, want)
	}
}

// TestCandidatesFor_RRPointerArithmetic pins the pick index for a
// capability candidate set: RR over candidates means idx % len(cand), so
// with two candidates the sequence is 0,1,0,1 regardless of how many
// idle agents exist overall.
func TestCandidatesFor_RRPointerArithmetic(t *testing.T) {
	idle := []string{"a1", "a2", "a3", "a4"}
	caps := map[string][]string{"a1": {"go"}, "a2": {"go"}}
	var got []string
	// Simulate the NextRR pointer advancing by 1 per pick (state.go).
	pointer := 0
	for i := 0; i < 4; i++ {
		cand, _ := candidatesFor(RouteCapability, idle, []string{"go"}, caps)
		pick := pointer % len(cand)
		got = append(got, cand[pick])
		pointer++
	}
	want := []string{"a1", "a2", "a1", "a2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RR over capability candidates = %v, want %v", got, want)
	}
}
