// SPDX-License-Identifier: AGPL-3.0-only

// automerge_bounds_test.go — the auto-merge line bound's count law
// (the owner's decision (a) on the line bound, LIA-830): the bound
// measures the volume of SHIPPED code — the cumulative
// additions+deletions over the files that are not Go test files
// (*_test.go). The file bound is unchanged (it counts files, not
// lines), so it has no count law to pin here.
//
// The pins: a mixed diff counts the non-test lines only; an all-test
// diff counts zero; a no-test diff counts the cumulative
// byte-for-byte (the pre-decision behavior); an empty list is the
// unavailable shape (a failed read, a truncated page) and degrades to
// the caller's fallback — the fail-closed direction (a degraded read
// can only over-count, never under-count).

package logic

import "testing"

func TestNonTestLineCountMixed(t *testing.T) {
	files := []FileDelta{
		{Path: "a.go", Additions: 10, Deletions: 2},
		{Path: "b_test.go", Additions: 100, Deletions: 50},
		{Path: "internal/store/c_test.go", Additions: 20, Deletions: 20},
		{Path: "c.go", Additions: 1, Deletions: 1},
	}
	// The non-test share: 12 + 2 = 14. The cumulative is 105 — the
	// bound must measure 14, not 105.
	if got := NonTestLineCount(files, 105); got != 14 {
		t.Fatalf("mixed = %d, want 14 (the non-test lines only)", got)
	}
}

func TestNonTestLineCountAllTest(t *testing.T) {
	files := []FileDelta{
		{Path: "a_test.go", Additions: 100, Deletions: 50},
		{Path: "b_test.go", Additions: 10, Deletions: 5},
	}
	// An all-test PR ships no code: zero against the bound, whatever
	// the cumulative.
	if got := NonTestLineCount(files, 165); got != 0 {
		t.Fatalf("all-test = %d, want 0", got)
	}
}

func TestNonTestLineCountNoTest(t *testing.T) {
	files := []FileDelta{
		{Path: "a.go", Additions: 10, Deletions: 2},
		{Path: "b.go", Additions: 1, Deletions: 1},
	}
	// A no-test diff is the pre-decision behavior byte-for-byte: the
	// count IS the cumulative.
	if got := NonTestLineCount(files, 14); got != 14 {
		t.Fatalf("no-test = %d, want 14 (the cumulative, byte-for-byte)", got)
	}
}

func TestNonTestLineCountUnavailable(t *testing.T) {
	// An empty list is the unavailable shape (the read failed, the
	// page truncated): the fallback stands. The fallback is the
	// cumulative — the fail-closed direction (over-count, refuse;
	// never under-count, merge).
	if got := NonTestLineCount(nil, 999); got != 999 {
		t.Fatalf("nil list = %d, want the fallback 999", got)
	}
	if got := NonTestLineCount([]FileDelta{}, 999); got != 999 {
		t.Fatalf("empty list = %d, want the fallback 999", got)
	}
}

func TestNonTestLineCountOnlyGoTestFilesExcluded(t *testing.T) {
	files := []FileDelta{
		// Non-Go test-adjacent names are NOT test files: only the
		// Go idiom (*_test.go) is excluded from the bound.
		{Path: "tests/x_test.py", Additions: 5, Deletions: 5},
		{Path: "x.test.go", Additions: 3, Deletions: 1},
		{Path: "x_test", Additions: 2, Deletions: 2},
		{Path: "y_test.go", Additions: 100, Deletions: 100},
	}
	// Everything but y_test.go counts: 10 + 4 + 4 = 18.
	if got := NonTestLineCount(files, 218); got != 18 {
		t.Fatalf("non-Go test names = %d, want 18 (only *_test.go is excluded)", got)
	}
}
