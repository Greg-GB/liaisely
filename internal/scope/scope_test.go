// SPDX-License-Identifier: AGPL-3.0-only

// scope_test.go — the scope-drift law's fixtures (M11, LIA-127,
// docs/llm-surfaces.md §2 fear 3): the glob match, the write-time
// validation, the protected trio, and the check itself — the acceptance
// criteria as pinned tests (out-of-scope → hit; in-scope → pass; a
// go.mod-only change → the automatic hit).
package scope_test

import (
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/scope"
)

// GlobMatch — the scope-glob law: '*' matches any run of characters
// (INCLUDING '/' — the match is over the changed-file list, not a
// filesystem walk), '?' matches exactly one character, everything else
// is literal.
func TestGlobMatch(t *testing.T) {
	cases := []struct {
		pattern, name string
		want          bool
	}{
		// exact names
		{"internal/logic/patch.go", "internal/logic/patch.go", true},
		{"internal/logic/patch.go", "internal/logic/patch_test.go", false},
		// '*' crosses '/'
		{"internal/*", "internal/logic/patch.go", true},
		{"internal/*", "internal/logic/deep/file.go", true},
		{"*.go", "internal/logic/patch.go", true},
		{"*test*", "internal/api/drift_test.go", true},
		{"*test*", "internal/api/drift.go", false},
		// a bare '*' is everything
		{"*", "go.mod", true},
		{"*", "a/b/c/d", true},
		// '?' is exactly one character (the pattern length must hold)
		{"internal/logic/pa?tch.go", "internal/logic/paatch.go", true},
		{"internal/logic/pa?tch.go", "internal/logic/paXtch.go", true},
		{"internal/logic/pa?tch.go", "internal/logic/patch.go", false},
		{"internal/logic/pa?tch.go", "internal/logic/paatch.go.bak", false},
		// literals are exact
		{"docs/llm-surfaces.md", "docs/llm-surfaces.md", true},
		{"docs/llm-surfaces.md", "docs/llm-surfaces.md.bak", false},
		// trailing star: the prefix form
		{"internal/store/*", "internal/store/tasks.go", true},
		{"internal/store/*", "internal/store/schema_v7.sql", true},
		{"internal/store/*", "internal/scope/scope.go", false},
		// empty pieces
		{"", "anything", false},
		{"", "", true},
		{"*", "", true},
		// no match
		{"internal/*", "external/logic/patch.go", false},
		{"a*", "b", false},
	}
	for _, c := range cases {
		if got := scope.GlobMatch(c.pattern, c.name); got != c.want {
			t.Errorf("GlobMatch(%q, %q) = %v, want %v", c.pattern, c.name, got, c.want)
		}
	}
}

// Validate — the write-time law: the declaration is machine-checkable
// scope, so a bad shape is refused, not cleaned.
func TestValidate(t *testing.T) {
	ok := []string{
		`internal/logic/*.go`,
		`docs/llm-surfaces.md`,
		`internal/store/schema_v?.sql`,
		`*.md`,
	}
	if err := scope.Validate(ok); err != nil {
		t.Fatalf("legal declaration refused: %v", err)
	}
	if err := scope.Validate(nil); err != nil {
		t.Fatalf("nil (the default scope) refused: %v", err)
	}

	bad := []string{
		"",                    // empty glob
		"  internal/logic/*",  // leading whitespace
		"internal/logic/* ",   // trailing whitespace
		"internal/logic/ x/*", // interior whitespace (uncarryable in the Scope: line)
		"/internal/logic/*",   // absolute
		"internal/../logic/*", // .. segment
	}
	for _, g := range bad {
		if err := scope.Validate([]string{g}); err == nil {
			t.Errorf("Validate(%q) accepted, want refusal", g)
		}
	}
	// A trailing slash is shape-legal (no segment is exactly '..'); it
	// simply matches nothing meaningful.
	if err := scope.Validate([]string{"internal/logic/"}); err != nil {
		t.Fatalf("trailing-slash glob refused: %v", err)
	}

	// Duplicates
	if err := scope.Validate([]string{"a/*", "a/*"}); err == nil {
		t.Error("duplicate accepted")
	}

	// The protected trio: in NO task's scope — exact names and any glob
	// that would match them.
	protected := []string{
		"go.mod",       // exact
		"go.sum",       // exact
		"openapi.json", // exact
		"*.mod",        // matches go.mod
		"go.*",         // matches go.mod
		"*",            // matches everything
		"*.json",       // matches openapi.json
		"open?pi.json", // matches openapi.json
	}
	for _, g := range protected {
		if err := scope.Validate([]string{g}); err == nil {
			t.Errorf("Validate(%q) accepted a trio-matching glob", g)
		}
	}
	// A near-miss is legal (different files).
	if err := scope.Validate([]string{"gomod.md", "openapi2.json", "go.mod.bak"}); err != nil {
		t.Errorf("near-miss trio names refused: %v", err)
	}
}

// IsProtected — the trio, exact repo-root names.
func TestIsProtected(t *testing.T) {
	for _, p := range []string{"go.mod", "go.sum", "openapi.json"} {
		if !scope.IsProtected(p) {
			t.Errorf("IsProtected(%q) = false", p)
		}
	}
	for _, p := range []string{"internal/go.mod", "docs/openapi.json", "go.mod.bak", "AGENTS.md"} {
		if scope.IsProtected(p) {
			t.Errorf("IsProtected(%q) = true", p)
		}
	}
}

// CheckFiles — the acceptance criteria, as fixtures:
//   - a PR touching an out-of-scope path → a hit
//   - an in-scope PR → no hits
//   - a go.mod-only change → an automatic hit (the protected trio)
//   - the default scope (empty line) → everything but the trio passes
func TestCheckFiles(t *testing.T) {
	// In-scope: every changed file matches a declared glob.
	if hits := scope.CheckFiles(
		[]string{"internal/logic/patch.go", "internal/logic/scope.go", "docs/llm-surfaces.md"},
		"internal/logic/*.go docs/llm-surfaces.md"); len(hits) != 0 {
		t.Fatalf("in-scope PR marked: %+v", hits)
	}

	// Out-of-scope: one file outside the declaration.
	hits := scope.CheckFiles(
		[]string{"internal/logic/patch.go", "internal/store/tasks.go"},
		"internal/logic/*.go")
	if len(hits) != 1 || hits[0].File != "internal/store/tasks.go" {
		t.Fatalf("out-of-scope hits = %+v, want the one store file", hits)
	}

	// The protected trio: an automatic hit no matter the declaration —
	// even a declaration that would match (the law is enforced here too;
	// the engine refuses such declarations at write time, but the check
	// is the CI-side law and does not trust the line).
	for _, trio := range []string{"go.mod", "go.sum", "openapi.json"} {
		if hits := scope.CheckFiles([]string{trio}, "*"); len(hits) != 1 || hits[0].File != trio {
			t.Fatalf("%s with a matching declaration: hits = %+v, want the automatic hit", trio, hits)
		}
		// ...and with a declaration that does not match at all.
		if hits := scope.CheckFiles([]string{trio}, "internal/logic/*.go"); len(hits) != 1 {
			t.Fatalf("%s: hits = %+v, want the hit", trio, hits)
		}
	}

	// A go.mod-only change auto-marks (the acceptance criterion).
	if hits := scope.CheckFiles([]string{"go.mod"}, ""); len(hits) != 1 || hits[0].File != "go.mod" {
		t.Fatalf("go.mod-only change: hits = %+v, want the automatic hit", hits)
	}

	// The default scope: empty line content — the whole repo minus the
	// trio passes.
	files := []string{"internal/logic/patch.go", "AGENTS.md", "docs/operations.md", ".github/workflows/scope-drift.yml"}
	if hits := scope.CheckFiles(files, ""); len(hits) != 0 {
		t.Fatalf("default scope marked: %+v", hits)
	}
	if hits := scope.CheckFiles(append(append([]string{}, files...), "go.sum"), ""); len(hits) != 1 {
		t.Fatalf("default scope + trio: hits = %+v, want the one trio hit", hits)
	}

	// '*' as a declared glob: everything but the trio passes (the trio
	// is in no task's scope).
	if hits := scope.CheckFiles([]string{"internal/a.go", "docs/b.md"}, "*"); len(hits) != 0 {
		t.Fatalf("declared '*': hits = %+v", hits)
	}
	if hits := scope.CheckFiles([]string{"openapi.json"}, "*"); len(hits) != 1 {
		t.Fatalf("declared '*' + trio: hits = %+v, want the one trio hit", hits)
	}

	// The diff order is preserved in the hits.
	hits = scope.CheckFiles([]string{"zz.go", "aa.go", "internal/logic/x.go"}, "internal/logic/*.go")
	if len(hits) != 2 || hits[0].File != "zz.go" || hits[1].File != "aa.go" {
		t.Fatalf("hit order = %+v", hits)
	}
}

// TestCheckFilesTestExpansion — the test-file expansion (M12, LIA-219):
// a changed *_test.go rides in when the declaration already covers its
// package (any declared glob names a file of the same directory) — the
// coverage floor's test files cost nothing (the PR #136 friction: a
// floor-landed test file off the declared line forced a PR-body edit
// plus an empty-commit re-trigger). Acceptance fixtures:
//
//	(1) a diff that adds only *_test.go in an already-covered package: green
//	(2) a diff that adds an out-of-scope production file: red
//	(3) the existing in-scope/out-of-scope fixtures: unchanged in outcome
func TestCheckFilesTestExpansion(t *testing.T) {
	// (1) The friction case: the declaration names the production file;
	// the floor's test file lands next to it.
	if hits := scope.CheckFiles(
		[]string{"internal/cli/config.go", "internal/cli/config_test.go"},
		"internal/cli/config.go internal/ghpoll/poller.go docs/operations.md"); len(hits) != 0 {
		t.Fatalf("test file next to a covered package marked: %+v", hits)
	}
	// A test file ALONE in a covered package: the package is covered by
	// the declaration, not by the diff.
	if hits := scope.CheckFiles(
		[]string{"internal/logic/patch_test.go"}, "internal/logic/patch.go"); len(hits) != 0 {
		t.Fatalf("covered package, test file alone: %+v", hits)
	}
	// Wildcards in the covering glob (the schema-file idiom).
	if hits := scope.CheckFiles(
		[]string{"internal/store/schema_v11_test.go"}, "internal/store/schema_v?.sql"); len(hits) != 0 {
		t.Fatalf("wildcard covering glob: %+v", hits)
	}
	// The repo-root package: the declaration names the root file.
	if hits := scope.CheckFiles([]string{"config_test.go"}, "config.go"); len(hits) != 0 {
		t.Fatalf("root package: %+v", hits)
	}
	// A declared glob that directly matches the test file needs no
	// expansion (behavior unchanged).
	if hits := scope.CheckFiles(
		[]string{"internal/logic/patch_test.go"}, "internal/logic/*.go"); len(hits) != 0 {
		t.Fatalf("directly matched test file: %+v", hits)
	}
	// The default scope (empty line) is untouched: test files included.
	if hits := scope.CheckFiles(
		[]string{"internal/cli/config_test.go", "internal/api/handlers_test.go"}, ""); len(hits) != 0 {
		t.Fatalf("default scope: %+v", hits)
	}

	// (2) A production file is never covered by the expansion.
	if hits := scope.CheckFiles(
		[]string{"internal/store/tasks.go"}, "internal/logic/patch.go"); len(hits) != 1 {
		t.Fatalf("out-of-scope production file: hits = %+v, want the one hit", hits)
	}

	// A test file in an UNCOVERED package is still a hit, with the
	// test-file reason.
	hits := scope.CheckFiles(
		[]string{"internal/api/handlers_test.go"}, "internal/logic/patch.go")
	if len(hits) != 1 || hits[0].File != "internal/api/handlers_test.go" ||
		!strings.Contains(hits[0].Reason, "test files") {
		t.Fatalf("uncovered-package test file: hits = %+v", hits)
	}
	// ...and the package is covered by neither sibling: production AND
	// test both stay hits.
	hits = scope.CheckFiles(
		[]string{"internal/store/tasks.go", "internal/store/tasks_test.go"}, "internal/logic/patch.go")
	if len(hits) != 2 {
		t.Fatalf("uncovered package, both file kinds: hits = %+v, want two", hits)
	}

	// Sub-package direction: a declaration naming a SUB-package file does
	// not cover the parent package — the test file stays a hit.
	hits = scope.CheckFiles(
		[]string{"internal/cli/x_test.go"}, "internal/cli/sub/config.go")
	if len(hits) != 1 || hits[0].File != "internal/cli/x_test.go" {
		t.Fatalf("sub-package declaration covering the parent: hits = %+v, want the one hit", hits)
	}
	// ...and a declaration naming the parent does not cover the
	// sub-package.
	hits = scope.CheckFiles(
		[]string{"internal/cli/sub/x_test.go"}, "internal/cli/config.go")
	if len(hits) != 1 || hits[0].File != "internal/cli/sub/x_test.go" {
		t.Fatalf("parent declaration covering the sub-package: hits = %+v, want the one hit", hits)
	}

	// A trio name covers no package: the trio is in NO task's scope
	// (refused at write time; the check does not trust the line) — the
	// root-package test file next to go.mod stays a hit.
	hits = scope.CheckFiles([]string{"x_test.go"}, "go.mod")
	if len(hits) != 1 || hits[0].File != "x_test.go" {
		t.Fatalf("trio name covering the root package: hits = %+v, want the one hit", hits)
	}
}
