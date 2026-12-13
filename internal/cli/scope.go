// SPDX-License-Identifier: AGPL-3.0-only

// scope.go — the scope-drift check surface (M11, LIA-127,
// docs/llm-surfaces.md §2 fear 3): the CI check that diffs a PR's
// changed files against the declared scope, promoted to a gate command.
// A gate is a program: reviewed once, applied to everything (the law
// lives in internal/scope; this file is its face).
//
//	scope check --base <sha> --head <sha> --scope <line>
//
// The check: `git diff --name-only <base> <head>` (the PR's changed
// files, repo-relative) against the PR body's pinned `Scope:` line
// content (AGENTS.md, "How changes ship": the part after the "Scope: "
// prefix; empty content = the default scope, the whole repo minus the
// protected trio). The line's PRESENCE is the caller's check (the
// workflow): a missing line is a drift hit before this runs.
//
// The protected trio (go.mod, go.sum, openapi.json) is in no task's
// scope: a change to one of them is a drift hit no matter what the
// line declares.
//
// The test-file expansion (M12, LIA-219): a changed *_test.go is in
// scope when the declaration already covers its package (any declared
// glob names a file of the same directory) — the law's details and
// fixtures live in internal/scope.
//
// Exit law (grep's law): 0 = in scope, 1 = drift hits (the check is
// red — the signal feeding the owner's queue; the workflow is
// non-blocking on purpose), 2 = operational error (the envelope on
// stderr). The command never opens a board: it is a pure git + file
// operation, so it works with or without $LIAISELY_URL.
package cli

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/scope"
)

func (a *App) cmdScope(args []string) int {
	if len(args) == 0 || args[0] != "check" {
		a.failf(model.CodeBadRequest,
			"usage: liaisely scope check --base <sha> --head <sha> --scope <line>")
		return 2
	}
	return a.cmdScopeCheck(args[1:])
}

func (a *App) cmdScopeCheck(args []string) int {
	fs := flag.NewFlagSet("scope check", flag.ContinueOnError)
	base := fs.String("base", "", "the PR's base commit sha (required)")
	head := fs.String("head", "", "the PR's head commit sha (required)")
	// scopeLine is the Scope: line content (after the "Scope: " prefix).
	// Empty (the zero value) = the default scope: the whole repo minus
	// the protected trio.
	scopeLine := fs.String("scope", "", "the PR body's Scope: line content (space-separated globs; empty = the default scope)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if *base == "" || *head == "" {
		a.failf(model.CodeBadRequest, "scope check: --base and --head are required")
		return 2
	}

	files, err := changedFiles(*base, *head)
	if err != nil {
		a.failf(model.CodeInternal, "scope check: %v", err)
		return 2
	}
	hits := scope.CheckFiles(files, *scopeLine)
	if len(hits) == 0 {
		fmt.Fprintf(os.Stderr, "scope-drift: clean (%d file(s) changed, all in the declared scope)\n", len(files))
		return 0
	}
	for _, h := range hits {
		fmt.Fprintf(os.Stdout, "%s: %s\n", h.File, h.Reason)
	}
	fmt.Fprintf(os.Stderr, "scope-drift: %d drift hit(s) of %d file(s) changed\n", len(hits), len(files))
	return 1
}

// changedFiles runs `git diff --name-only <base> <head>` in the current
// directory and returns the changed files (repo-relative, one per line,
// the check's input surface). The git child runs with the GIT_*
// variables scrubbed: an inherited GIT_DIR/GIT_WORK_TREE (a pre-push
// hook exports both) would point the diff at the wrong repository.
func changedFiles(base, head string) ([]string, error) {
	cmd := exec.Command("git", "diff", "--name-only", base, head)
	cmd.Env = scrubGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff %s %s: %v", base, head, err)
	}
	return splitLines(string(out)), nil
}

// scrubGitEnv returns the process environment without the GIT_*
// variables (see the same helper in internal/scan).
func scrubGitEnv() []string {
	env := os.Environ()
	kept := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, "GIT_") {
			kept = append(kept, kv)
		}
	}
	return kept
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			if i > start {
				out = append(out, s[start:i])
			}
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}
