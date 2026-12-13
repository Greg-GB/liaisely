// SPDX-License-Identifier: AGPL-3.0-only

// skill_test.go — the `skill` verb (LIA-216, stamped in LIA-710):
// `liaisely skill` is the binary acting as installer — it prints the
// repo's own skill with exactly one decoration, a `source: <stamp>`
// frontmatter line carrying the identity of the serving binary (the
// freshness check is stamp vs /healthz, the one-step comparison the
// client-drift law already uses). The embed itself stays the reviewed
// copy byte for byte (skills.TestUsageMatchesRepoFile); the decoration
// happens at serve time, in cmdSkill.
package cli

import (
	"os"
	"strings"
	"testing"
)

func TestSkillPrintsRepoSkillStamped(t *testing.T) {
	repoFile := "../../skills/liaisely-usage/SKILL.md"
	want, err := os.ReadFile(repoFile)
	if err != nil {
		t.Fatalf("read %s: %v", repoFile, err)
	}
	if len(want) == 0 {
		t.Fatalf("%s is empty — the embed source must not be empty", repoFile)
	}

	stamp := "abc123def456"
	// cmdSkill is stateless (it reads only a.Version and the embed), so
	// the stamp test builds a bare App — no board, no DB.
	a := &App{Version: stamp}
	c := runCaptured(t, func() int { return a.cmdSkill([]string{}) })
	if c.code != 0 {
		t.Fatalf("skill: exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	if c.stderr != "" {
		t.Fatalf("skill must print nothing but the skill to stdout (stderr: %s)", c.stderr)
	}
	out := c.stdout
	if !strings.HasPrefix(out, "---\n") {
		t.Fatalf("output must start with the YAML frontmatter delimiter, got %q", out[:min(20, len(out))])
	}

	// The decoration: exactly one `source: <stamp>` line, inside the
	// frontmatter block (after the opening ---, before the closing ---).
	line := "source: " + stamp + "\n"
	idx := strings.Index(out, line)
	if idx < 0 {
		t.Fatalf("served copy must carry the serving binary's stamp in the frontmatter:\n%s", out[:min(400, len(out))])
	}
	if n := strings.Count(out, line); n != 1 {
		t.Fatalf("the stamp line appears %d times, want exactly 1", n)
	}
	rest := out[len("---\n"):]
	closeRel := strings.Index(rest, "---\n")
	if closeRel < 0 {
		t.Fatal("no closing frontmatter delimiter in the served copy")
	}
	if idx < len("---\n") || idx > closeRel {
		t.Fatalf("the stamp line (at %d) is not inside the frontmatter block (closes at %d)", idx, closeRel)
	}

	// Stripping the stamp line yields the repo file byte for byte — the
	// decoration adds exactly one line and changes nothing else.
	if stripped := strings.Replace(out, line, "", 1); stripped != string(want) {
		t.Fatalf("served copy minus the stamp line must equal the repo file byte for byte (got %d bytes, want %d)",
			len(stripped), len(want))
	}
}

func TestSkillStampFallsBackToDev(t *testing.T) {
	// A build with no VCS information stamps "dev" (the unverifiable
	// marker) — the served copy says so instead of pretending.
	a := &App{Version: ""}
	c := runCaptured(t, func() int { return a.cmdSkill([]string{}) })
	if c.code != 0 {
		t.Fatalf("skill: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if !strings.Contains(c.stdout, "source: dev\n") {
		t.Fatalf("an unstamped build must serve 'source: dev', got:\n%s", c.stdout[:min(200, len(c.stdout))])
	}
}

func TestSkillRefusesExtraArgs(t *testing.T) {
	v := newVerbApp(t, "default")
	c := v.call(t, "skill", "--bogus")
	if c.code != 1 {
		t.Fatalf("skill with an unknown flag: exit %d, want 1 (flag parse error)", c.code)
	}
	if c.stderr == "" {
		t.Fatal("the flag error must say so on stderr")
	}
	if c.stdout != "" {
		t.Fatalf("the flag error must not print the skill (stdout: %q)", c.stdout)
	}
}
