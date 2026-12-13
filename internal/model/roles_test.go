// SPDX-License-Identifier: AGPL-3.0-only

// roles_test.go — the closed role vocabulary (LIA-441): the fail-closed
// law — an unknown token is a named refusal at write time, and the
// input hygiene (trim, lowercase, dedupe) cannot drift from the
// capabilities entry point.
package model

import (
	"strings"
	"testing"
)

func TestNormalizeRoles(t *testing.T) {
	got, err := NormalizeRoles([]string{" Reviewer ", "developer", "reviewer"})
	if err != nil {
		t.Fatalf("vocabulary tokens refused: %v", err)
	}
	want := []string{"reviewer", "developer"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v (dedupe)", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v (trim, lowercase, input order)", got, want)
		}
	}
	// The closed vocabulary: an unknown token is a named refusal, not a
	// default (a typo'd role would silently break review routing).
	if _, err := NormalizeRoles([]string{"guru"}); err == nil {
		t.Fatal("unknown role accepted, want the named refusal")
	} else if !strings.Contains(err.Error(), "unknown role") {
		t.Fatalf("refusal must name the token: %v", err)
	}
	// The hygiene law rides the capabilities entry point: an empty
	// token is a client error, not a silent drop.
	if _, err := NormalizeRoles([]string{"", "reviewer"}); err == nil {
		t.Fatal("empty token accepted, want the error")
	}
}
