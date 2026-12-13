// SPDX-License-Identifier: AGPL-3.0-only

// paths_test.go — the declared-scope field (M11, LIA-127,
// docs/llm-surfaces.md §2 fear 3) through the CLI face: `task add
// --path` (creation) and `task patch --path` (the patch surface), plus
// the `scope check` gate command.
//
// The engine law is pinned at the logic layer (internal/logic/scope.go +
// scope_test.go, the law itself in internal/scope). These tests pin the
// FACE: a loop agent can declare and clear a task's scope using only the
// CLI, in local mode, and face errors ride the standing exit-code ladder
// (0 ok · 1 error class · 3 version conflict · 4 other 409-class).
package cli_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// scrubGitEnv returns the process environment without the GIT_*
// variables: a spawned git must discover its repository from the
// working directory, never from an inherited GIT_DIR or GIT_WORK_TREE
// (git's pre-push hook exports both; these tests run under it).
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

// runInDir is run with the subprocess's working directory pinned:
// `scope check` runs `git diff` in the current directory, so the check
// must execute inside the test's own throwaway repo, not the one this
// tree lives in.
func runInDir(t *testing.T, dir string, over map[string]string, args ...string) (int, []byte, []byte) {
	t.Helper()
	cmd := exec.Command(binPath, args...)
	cmd.Dir = dir
	cmd.Env = testEnv(t, over)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("run %v: %v", args, err)
		}
	}
	return code, stdout.Bytes(), stderr.Bytes()
}

// TestTaskAddAndPatchPaths — local mode: the declaration at creation, the
// assignee-only patch, write-time validation, and the clear.
func TestTaskAddAndPatchPaths(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "paths.db")
	const (
		owner = "scope-owner"
		other = "scope-other"
	)

	runOK(t, nil, nil, "init", "--db", db)

	// Creation carries the declaration (any creator: the scope is
	// declared with the task).
	var t1 model.Task
	runOK(t, nil, &t1, "task", "add", "--db", db, "--agent", owner,
		"--title", "Scoped task",
		"--path", "internal/logic/*.go", "--path", "docs/llm-surfaces.md")
	if len(t1.Paths) != 2 || t1.Paths[0] != "internal/logic/*.go" || t1.Paths[1] != "docs/llm-surfaces.md" {
		t.Fatalf("add: paths %+v", t1.Paths)
	}
	v := t1.Version

	// The declaration survives a fresh read (the field rides the read
	// faces — the context pack carries it).
	var got model.TaskState
	runOK(t, nil, &got, "task", "get", "--db", db, "LIA-1")
	if got.Task == nil || len(got.Task.Paths) != 2 {
		t.Fatalf("get: %+v", got.Task)
	}

	// Creation refuses a trio-matching glob (the write-time law, mirrored
	// through the face).
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "add", "--db", db, "--agent", owner,
		"--title", "Bad scope", "--path", "go.mod")

	// The patch law: assignee-only (mirroring the artifact law).
	runOK(t, nil, &t1, "task", "move", "--db", db, "--agent", owner, "LIA-1", "--to", "ready")
	var cr model.ClaimResult
	runOK(t, nil, &cr, "task", "claim", "--db", db, "--agent", owner, "LIA-1")
	v = cr.Task.Version

	// Non-assignee: NOT_ASSIGNEE (exit 4), row untouched.
	wantCode(t, nil, 4, model.CodeNotAssignee,
		"task", "patch", "--db", db, "--agent", other, "LIA-1",
		"--path", "internal/store/*.go", "--version", itoa(v))

	// Assignee: set replaces the list whole; version bumps.
	var set model.Task
	runOK(t, nil, &set, "task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--path", "internal/logic/*.go", "--path", "internal/scope/*.go",
		"--version", itoa(v))
	if len(set.Paths) != 2 || set.Paths[1] != "internal/scope/*.go" {
		t.Fatalf("set: %+v", set.Paths)
	}
	if set.Version <= v {
		t.Fatalf("set must bump the version: %d -> %d", v, set.Version)
	}
	v = set.Version

	// Write-time validation through the face: the trio is in no task's
	// scope (BAD_REQUEST, row untouched).
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--path", "*.mod", "--version", itoa(v))
	// And an uncarryable glob (whitespace — the Scope: line is
	// space-separated).
	wantCode(t, nil, 1, model.CodeBadRequest,
		"task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--path", "internal/logic/*.go docs/*.md", "--version", itoa(v))

	// Stale version → VERSION_CONFLICT (exit 3).
	wantCode(t, nil, 3, model.CodeVersionConflict,
		"task", "patch", "--db", db, "--agent", owner, "LIA-1",
		"--path", "internal/logic/*.go", "--version", "1")

	// The row survived every refusal.
	var after model.TaskState
	runOK(t, nil, &after, "task", "get", "--db", db, "LIA-1")
	if after.Task == nil || len(after.Task.Paths) != 2 || after.Task.Version != v {
		t.Fatalf("row changed by refusals: %+v", after.Task)
	}
}

// TestScopeCheck — the gate command over a real git history: the exit law
// (0 in scope, 1 drift hits, 2 error) and the protected trio. The workflow
// (docs: .github/workflows/scope-drift.yml) is a thin shell over exactly
// this command, so the command's behavior IS the check.
func TestScopeCheck(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(scrubGitEnv(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	commit := func() string {
		t.Helper()
		write("go.mod", "module x\n")
		git("add", "-A")
		git("commit", "-q", "-m", "c")
		return git("rev-parse", "HEAD")
	}
	base := commit()

	// An in-scope change: only the declared path → exit 0.
	write("internal/logic/x.go", "package logic\n")
	git("add", "-A")
	git("commit", "-q", "-m", "in scope")
	inScope := git("rev-parse", "HEAD")
	code, out, errOut := runInDir(t, repo, nil, "scope", "check",
		"--base", base, "--head", inScope, "--scope", "internal/logic/*.go")
	if code != 0 {
		t.Fatalf("in-scope: exit %d, want 0: %s%s", code, out, errOut)
	}

	// An out-of-scope change → exit 1, the hit on stdout.
	write("internal/store/y.go", "package store\n")
	git("add", "-A")
	git("commit", "-q", "-m", "out of scope")
	drift := git("rev-parse", "HEAD")
	code, out, errOut = runInDir(t, repo, nil, "scope", "check",
		"--base", base, "--head", drift, "--scope", "internal/logic/*.go")
	if code != 1 {
		t.Fatalf("out-of-scope: exit %d, want 1: %s%s", code, out, errOut)
	}
	if !strings.Contains(string(out), "internal/store/y.go") {
		t.Fatalf("the hit must name the file: %s", out)
	}

	// The protected trio: an automatic hit no matter the declaration
	// (the default scope line is empty).
	write("go.sum", "h1=x\n")
	git("add", "-A")
	git("commit", "-q", "-m", "trio")
	trio := git("rev-parse", "HEAD")
	code, out, errOut = runInDir(t, repo, nil, "scope", "check",
		"--base", base, "--head", trio, "--scope", "")
	if code != 1 {
		t.Fatalf("trio: exit %d, want 1: %s%s", code, out, errOut)
	}
	if !strings.Contains(string(out), "go.sum") {
		t.Fatalf("the trio hit must name the file: %s", out)
	}
	// ...even a declaration that would match (the check does not trust
	// the line).
	code, out, errOut = runInDir(t, repo, nil, "scope", "check",
		"--base", base, "--head", trio, "--scope", "*")
	if code != 1 || !strings.Contains(string(out), "go.sum") {
		t.Fatalf("trio under '*': exit %d: %s%s", code, out, errOut)
	}

	// Operational errors → exit 2 (the envelope on stderr).
	code, out, errOut = runInDir(t, repo, nil, "scope", "check",
		"--base", "no-such-sha", "--head", trio, "--scope", "")
	if code != 2 {
		t.Fatalf("bad base: exit %d, want 2: %s%s", code, out, errOut)
	}
	code, out, errOut = runInDir(t, repo, nil, "scope", "check",
		"--head", trio, "--scope", "")
	if code != 2 {
		t.Fatalf("missing base flag: exit %d, want 2: %s%s", code, out, errOut)
	}
}
