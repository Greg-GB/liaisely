// SPDX-License-Identifier: AGPL-3.0-only

// Package scope — the scope-drift law (M11, LIA-127,
// docs/llm-surfaces.md §2 fear 3): a task carries the path globs its
// work is allowed to touch, and a CI check diffs the PR's changed files
// against the declared scope. The law as a program:
//
//   - a task's `paths` is a list of repo-relative globs. The match is a
//     text match over the changed-file list (not a filesystem walk):
//     '*' matches any run of characters, including '/', and '?' matches
//     exactly one character;
//   - the protected trio (go.mod, go.sum, openapi.json) is in NO task's
//     scope: a declared glob that matches one of the three is refused at
//     write time, and the check counts any change to them as a drift hit
//     no matter what the PR declares — the no-new-deps and wire-contract
//     laws stop being prose;
//   - an empty declaration is the DEFAULT scope: the whole repo minus the
//     trio;
//   - the test-file expansion (M12, LIA-219): the coverage floor lands a
//     Go test file in the same PR as the production data it covers, so a
//     changed `*_test.go` is in scope when the declaration already
//     covers its package (any declared glob names a file of the same
//     directory). Still a text check over the declaration — no
//     filesystem walk. A test file in an uncovered package is still a
//     hit, and a production file is never covered this way;
//   - the scope travels to CI in the PR body's pinned `Scope:` line
//     (AGENTS.md, "How changes ship"): GitHub cannot reach the board
//     (private network, no inbound), so the PR body is the carry — the
//     line's content is the task's declared scope (empty content = the
//     default), and a missing line is a drift hit before the diff runs.
package scope

import (
	"fmt"
	"strings"
)

// Protected is the out-of-scope trio (docs/llm-surfaces.md §2 fear 3):
// the dependency surface (go.mod, go.sum — the no-new-deps law, plan §21)
// and the wire contract (openapi.json). A change to one of them is an
// automatic drift hit, and no declaration can cover it.
var Protected = []string{"go.mod", "go.sum", "openapi.json"}

// GlobMatch reports whether name matches the scope pattern: '*' matches
// any run of characters (including '/'), '?' matches exactly one
// character, and every other character matches literally.
func GlobMatch(pattern, name string) bool {
	// Two-pointer wildcard match: a '*' remembers its position and
	// backtracks one character at a time when the rest fails.
	pi, si := 0, 0
	star, mark := -1, 0
	for si < len(name) {
		switch {
		case pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == name[si]):
			pi++
			si++
		case pi < len(pattern) && pattern[pi] == '*':
			star, mark = pi, si
			pi++
		case star >= 0:
			mark++
			pi = star + 1
			si = mark
		default:
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

// Validate is the write-time law for a task's declared paths (engine
// create and patch): the declaration is machine-checkable scope, so a
// bad shape is refused, not cleaned.
func Validate(paths []string) error {
	seen := make(map[string]bool, len(paths))
	for _, g := range paths {
		if g == "" {
			return fmt.Errorf("paths: empty glob")
		}
		if strings.ContainsAny(g, " \t") {
			return fmt.Errorf("paths: %q must not contain whitespace (the Scope: line is space-separated)", g)
		}
		if strings.TrimSpace(g) != g {
			return fmt.Errorf("paths: %q must not carry leading or trailing whitespace", g)
		}
		if strings.HasPrefix(g, "/") {
			return fmt.Errorf("paths: %q must be repo-relative (no leading /)", g)
		}
		for _, seg := range strings.Split(g, "/") {
			if seg == ".." {
				return fmt.Errorf("paths: %q must not carry a .. segment (the match is repo-relative)", g)
			}
		}
		if seen[g] {
			return fmt.Errorf("paths: %q declared twice", g)
		}
		seen[g] = true
		for _, p := range Protected {
			if GlobMatch(g, p) {
				return fmt.Errorf("paths: %q matches protected %s — the trio (go.mod, go.sum, openapi.json) is in no task's scope", g, p)
			}
		}
	}
	return nil
}

// Hit is one drift finding: a changed file outside the declared scope.
type Hit struct {
	File   string `json:"file"`
	Reason string `json:"reason"`
}

// IsProtected reports whether the repo-relative path is one of the
// protected trio files (exact name: the trio lives at the repo root).
func IsProtected(path string) bool {
	for _, p := range Protected {
		if path == p {
			return true
		}
	}
	return false
}

// CheckFiles is the scope law over a PR's changed files (repo-relative
// paths, as `git diff --name-only <base> <head>` reports them) and the
// PR body's Scope: line content (the part after the "Scope: " prefix;
// empty content = the default scope: the whole repo minus the trio).
// It returns the drift hits — empty when the PR stays in scope.
//
// The test-file expansion (M12, LIA-219): a changed Go test file
// (`*_test.go`) is in scope when the declaration already covers its
// package (packageCovered) — the coverage floor's test files ride in
// with the production code they sit next to.
//
// The line's PRESENCE is the caller's check: a missing Scope: line is a
// hit before this runs (the caller cannot distinguish "line absent" from
// "default scope" — only the body can). There is no malformed-line error
// here: under the scope-glob law (only '*' and '?' are special) every
// string is a well-formed declaration.
func CheckFiles(files []string, scopeLine string) []Hit {
	var hits []Hit
	globs := strings.Fields(scopeLine)
	for _, f := range files {
		if IsProtected(f) {
			hits = append(hits, Hit{
				File:   f,
				Reason: "protected: the trio (go.mod, go.sum, openapi.json) is in no task's scope",
			})
			continue
		}
		if len(globs) == 0 {
			continue // default scope: the whole repo minus the trio
		}
		if inGlobs(f, globs) {
			continue
		}
		// The test-file expansion (M12, LIA-219): a Go test file is already
		// covered when the declaration names a file of its package.
		if isGoTestFile(f) && packageCovered(globs, dirOf(f)) {
			continue
		}
		reason := "not in the declared scope"
		if isGoTestFile(f) {
			reason = "not in the declared scope (test files ride in only in packages the declaration already covers)"
		}
		hits = append(hits, Hit{File: f, Reason: reason})
	}
	return hits
}

// inGlobs reports whether the path matches any declared glob.
func inGlobs(f string, globs []string) bool {
	for _, g := range globs {
		if GlobMatch(g, f) {
			return true
		}
	}
	return false
}

// isGoTestFile — the Go test-file convention: the _test.go suffix.
func isGoTestFile(f string) bool {
	return strings.HasSuffix(f, "_test.go")
}

// dirOf is the package directory of a repo-relative path: the part
// before the last '/' (the empty string for a repo-root file).
func dirOf(f string) string {
	if i := strings.LastIndex(f, "/"); i >= 0 {
		return f[:i]
	}
	return ""
}

// packageCovered reports whether the declaration already covers the
// package dir: any declared glob names at least one file directly in it
// (the test-file expansion's predicate, M12, LIA-219). The match stays
// a text question over the declaration — no filesystem walk: the check
// sees only the changed files and the line, never the repo. A trio
// name covers no package: the trio is in NO task's scope.
func packageCovered(globs []string, dir string) bool {
	for _, g := range globs {
		if IsProtected(g) {
			continue
		}
		if namesFileIn(g, dir) {
			return true
		}
	}
	return false
}

// namesFileIn reports whether the glob matches some path of the package
// dir — dir + "/" + name (dir "" is the repo root, so the path is just
// the name) with name non-empty and slash-free: a file DIRECTLY in the
// package, not a file of a sub-package. The match is existential over
// all names under the repo glob semantics ('*' spans '/'), so a
// spanning declaration covers every package its text reaches — the
// same matching the scope-drift check applies to production files.
func namesFileIn(g, dir string) bool {
	prefix := dir
	if dir != "" {
		prefix += "/"
	}
	return canMatchTail(g, prefix)
}

// canMatchTail reports whether the glob matches some string of the form
// prefix + name with name non-empty and slash-free — the pattern
// consumes the fixed prefix, then one or more non-slash characters.
//
// It is GlobMatch asked existentially over the family of all
// prefix+name strings. The scan is two-pointer like GlobMatch's, but
// past the prefix every target character is under our control (any
// character but '/'), so the pattern is replayed against an unknown
// tail: a memoized DFS over (pattern index, prefix index), with the
// tail collapsed to one state once its first character is consumed
// (past that the tail is unconstrained — "non-empty, no slash").
// Termination: the pattern is fully consumed AND the name was
// non-empty (at least one tail character consumed).
func canMatchTail(pattern, prefix string) bool {
	m := len(prefix)
	const no, yes = 0, 1
	memo := make(map[[2]int]int, (len(pattern)+1)*(m+2))
	var dfs func(pi, si int) bool
	dfs = func(pi, si int) bool {
		if pi == len(pattern) {
			return si == m+1 // matched, and the name was non-empty
		}
		if v, ok := memo[[2]int{pi, si}]; ok {
			return v == yes
		}
		var ok bool
		switch c := pattern[pi]; {
		case c == '*':
			// zero characters: drop the star.
			ok = dfs(pi+1, si)
			// one character: the fixed prefix character, or a tail
			// character (any but '/'). In the tail state (si == m+1)
			// there is no one-character branch: the name is already
			// non-empty and unconstrained, so one more character
			// leaves the SAME state — the zero branch already covers
			// it, and following the one branch would recurse on the
			// state being computed (the "*/*" class hung before the
			// fix). Termination: every recursive call advances pi or
			// moves si toward m+1.
			if !ok {
				if si < m {
					ok = dfs(pi, si+1)
				} else if si == m {
					ok = dfs(pi, m+1)
				}
			}
		case si < m:
			// fixed prefix character: the literal must equal it, '?'
			// matches it.
			ok = (c == '?' || c == prefix[si]) && dfs(pi+1, si+1)
		default:
			// tail character (any but '/'): a literal names it, '?'
			// matches one; '/' can never occur in the name.
			ok = c != '/' && dfs(pi+1, m+1)
		}
		memo[[2]int{pi, si}] = no
		if ok {
			memo[[2]int{pi, si}] = yes
		}
		return ok
	}
	return dfs(0, 0)
}
