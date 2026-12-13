// SPDX-License-Identifier: AGPL-3.0-only

// trailer_test.go — the no-Co-authored-by-trailer gate through the
// CLI face (M13, LIA-553): `trailer check --base --head --body` over
// a throwaway repo, the fixture pattern of TestScopeCheck (paths_test
// .go). The law's own fixtures live in internal/trailer; these pin
// the FACE — the git range, the body file, the exit-code ladder
// (0 clean · 1 hits · 2 operational error).
package cli_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestTrailerCheck(t *testing.T) {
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
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	commit := func(msg string) string {
		t.Helper()
		git("add", "-A")
		git("commit", "-q", "-m", msg)
		return git("rev-parse", "HEAD")
	}
	bodyFile := func(name, content string) string {
		t.Helper()
		p := filepath.Join(tmp, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write body %s: %v", name, err)
		}
		return p
	}

	write("base.txt", "base\n")
	base := commit("base\n")

	// A clean commit + a clean body → exit 0.
	write("a.txt", "x\n")
	clean := commit("clean work\n")
	body := bodyFile("body-clean.txt", "title\n\nplain body, no trailer\n")
	code, out, errOut := runInDir(t, repo, nil, "trailer", "check",
		"--base", base, "--head", clean, "--body", body)
	if code != 0 {
		t.Fatalf("clean: exit %d, want 0: %s%s", code, out, errOut)
	}

	// A planted commit trailer → exit 1; the hit names the sha and the
	// line.
	write("b.txt", "y\n")
	trailered := commit("work\n\nCo-authored-by: Someone <someone@local>\n")
	code, out, errOut = runInDir(t, repo, nil, "trailer", "check",
		"--base", base, "--head", trailered, "--body", body)
	if code != 1 {
		t.Fatalf("commit trailer: exit %d, want 1: %s%s", code, out, errOut)
	}
	if !strings.Contains(string(out), trailered) {
		t.Fatalf("the hit must name the commit: %s", out)
	}
	if !strings.Contains(string(out), "Co-authored-by: Someone <someone@local>") {
		t.Fatalf("the hit must name the line: %s", out)
	}

	// A planted body trailer (git's canonical spelling) → exit 1; the
	// hit names the body.
	bodyBad := bodyFile("body-bad.txt", "title\n\nbody text\n\nCo-Authored-By: Someone <someone@local>\n")
	code, out, errOut = runInDir(t, repo, nil, "trailer", "check",
		"--base", base, "--head", clean, "--body", bodyBad)
	if code != 1 {
		t.Fatalf("body trailer: exit %d, want 1: %s%s", code, out, errOut)
	}
	if !strings.Contains(string(out), "body:") {
		t.Fatalf("the hit must name the body: %s", out)
	}

	// A prose mention of the law is not a trailer → exit 0 (the
	// discussion of this very law must not trip its own gate).
	bodyProse := bodyFile("body-prose.txt",
		"title\n\nthe rule says no Co-authored-by line in PR bodies — see AGENTS.md\n")
	code, out, errOut = runInDir(t, repo, nil, "trailer", "check",
		"--base", base, "--head", clean, "--body", bodyProse)
	if code != 0 {
		t.Fatalf("prose mention: exit %d, want 0: %s%s", code, out, errOut)
	}

	// Both faces at once: two hits, one per source.
	bodyBoth := bodyFile("body-both.txt", "title\n\nCo-authored-by: Body <b@l>\n")
	code, out, errOut = runInDir(t, repo, nil, "trailer", "check",
		"--base", base, "--head", trailered, "--body", bodyBoth)
	if code != 1 {
		t.Fatalf("both: exit %d, want 1: %s%s", code, out, errOut)
	}
	if !strings.Contains(string(out), trailered) || !strings.Contains(string(out), "body:") {
		t.Fatalf("both hits must be present: %s", out)
	}
}
