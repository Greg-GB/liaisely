// SPDX-License-Identifier: AGPL-3.0-only

// capabilities_test.go — capability-set normalization and intersection
// (plan M7 §4.1, D0): the deterministic core of routing and triage.
package model

import (
	"reflect"
	"testing"
)

func TestNormalizeCapabilities_CanonicalForm(t *testing.T) {
	got, err := NormalizeCapabilities([]string{" Go ", "go", "REVIEW", "review"})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	// trim + lowercase + dedup (first occurrence wins):
	want := []string{"go", "review"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalize = %v, want %v", got, want)
	}
}

func TestNormalizeCapabilities_Errors(t *testing.T) {
	cases := []struct {
		name string
		in   []string
	}{
		{"empty token", []string{"go", "  "}},
		{"too long", []string{string(make([]byte, MaxCapabilityLen+1))}},
		{"too many", func() []string {
			out := make([]string, 0, MaxCapabilities+1)
			for i := 0; i <= MaxCapabilities; i++ {
				out = append(out, string(rune('a'+i%26))+string(rune('0'+i%10)))
			}
			return out
		}()},
	}
	for _, tc := range cases {
		if _, err := NormalizeCapabilities(tc.in); err == nil {
			t.Errorf("%s: want error, got nil", tc.name)
		}
	}
}

func TestNormalizeCapabilities_EmptySetIsNil(t *testing.T) {
	// An empty (nil) input is a valid empty set: routing treats nil caps as
	// "unknown", never as an error.
	got, err := NormalizeCapabilities(nil)
	if err != nil {
		t.Fatalf("normalize(nil): %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("normalize(nil) = %v, want empty", got)
	}
}

func TestCapabilityIntersection(t *testing.T) {
	cases := []struct {
		a, b []string
		want int
	}{
		{[]string{"go", "review"}, []string{"go"}, 1},
		{[]string{"go", "review"}, []string{"go", "verify", "go"}, 1}, // multiplicity-free
		{[]string{"go", "review"}, []string{"verify"}, 0},
		{nil, []string{"go"}, 0},
		{[]string{"go"}, nil, 0},
		{[]string{"go", "review"}, []string{"go", "review"}, 2},
	}
	for i, tc := range cases {
		if got := CapabilityIntersection(tc.a, tc.b); got != tc.want {
			t.Errorf("case %d: intersection(%v, %v) = %d, want %d", i, tc.a, tc.b, got, tc.want)
		}
	}
}
