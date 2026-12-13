// SPDX-License-Identifier: AGPL-3.0-only

// tail_test.go — canMatchTail, the existential glob match behind the
// test-file expansion (M12, LIA-219). Direct (internal package: the
// function is unexported), branch by branch: the coverage floor's bar
// on scope.go stands on these, and the tail-star cases pin the
// termination fix — before it, a star sitting in the tail state with a
// failing zero branch (the "*/*" class) recursed on its own state.
package scope

import "testing"

func TestCanMatchTail(t *testing.T) {
	cases := []struct {
		name          string
		pattern, pref string
		want          bool
	}{
		// the canonical case: a declaration glob names the test file's
		// package.
		{"star names the tail", "internal/scope/*.go", "internal/scope/", true},
		{"root package", "*.go", "", true},
		{"star zero then tail", "a*", "a/", true},
		{"literal tail after star", "a/*.go", "a/", true},
		{"slash literal in the prefix", "a/b", "a/", true},
		{"star consumes a prefix character", "a*/x", "ab/", true},

		// the name must be NON-EMPTY: a glob that runs out exactly at
		// the prefix end names no file.
		{"empty name is no file", "a", "a/", false},
		{"trailing slash names no file", "a/*/", "a/", false},

		// mismatches.
		{"literal prefix mismatch", "b", "x/", false},
		{"question mark in the prefix", "?x/foo", "xx/", true},
		{"question mark in the name", "a/?b", "a/", true},
		{"slash can never be in the name", "a/b", "", false},

		// termination: a star in the tail state with a failing zero
		// branch. Before the fix these recursed forever (the CI job
		// that would have caught it never got the chance — the race
		// step flaked first).
		{"star-slash names no root file", "*/*", "", false},
		{"double star terminates", "**", "a", true},
		{"subdir star does not name the sibling", "a/*", "ab/", false},

		// a no-state reached twice through the memo: the trailing '/'
		// can never sit in the name, and the prefix carries no '/', so
		// every star state computes false and the later star routes
		// read it back from the memo.
		{"double star slash, no slash to consume", "**/", "a", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := canMatchTail(c.pattern, c.pref); got != c.want {
				t.Fatalf("canMatchTail(%q, %q) = %v, want %v", c.pattern, c.pref, got, c.want)
			}
		})
	}
}
