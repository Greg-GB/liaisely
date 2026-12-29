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
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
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

// refFailFS lets ReadDir succeed but makes every file read fail — the
// injected-failure shape writeSkillTree's error branches are tested with.
type refFailFS struct{ fs.FS }

func (f refFailFS) Open(name string) (fs.File, error) {
	inner, err := f.FS.Open(name)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(name, ".md") {
		return nil, errors.New("injected read failure")
	}
	return inner, nil
}

func TestSkillOutWritesTree(t *testing.T) {
	dir := t.TempDir()
	stamp := "abc123def456"
	a := &App{Version: stamp}
	c := runCaptured(t, func() int { return a.cmdSkill([]string{"--out", dir}) })
	if c.code != 0 {
		t.Fatalf("skill --out: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if c.stdout != "" || c.stderr != "" {
		t.Fatalf("skill --out must be silent on success (stdout: %q stderr: %q)", c.stdout, c.stderr)
	}

	// SKILL.md: stamped, and stripping the stamp yields the repo file.
	repoFile := "../../skills/liaisely-usage/SKILL.md"
	want, err := os.ReadFile(repoFile)
	if err != nil {
		t.Fatalf("read %s: %v", repoFile, err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if err != nil {
		t.Fatalf("read installed SKILL.md: %v", err)
	}
	line := "source: " + stamp + "\n"
	if !strings.Contains(string(got), line) {
		t.Fatal("installed SKILL.md must carry the serving binary's stamp")
	}
	if stripped := strings.Replace(string(got), line, "", 1); stripped != string(want) {
		t.Fatal("installed SKILL.md minus the stamp must equal the repo file byte for byte")
	}

	// references/: every repo reference file, verbatim, no more no less.
	repoRefs, err := os.ReadDir("../../skills/liaisely-usage/references")
	if err != nil {
		t.Fatalf("read repo references: %v", err)
	}
	gotRefs, err := os.ReadDir(filepath.Join(dir, "references"))
	if err != nil {
		t.Fatalf("read installed references: %v", err)
	}
	if len(gotRefs) != len(repoRefs) {
		t.Fatalf("installed %d references, repo has %d", len(gotRefs), len(repoRefs))
	}
	for i, e := range repoRefs {
		_rb, err := os.ReadFile(filepath.Join("../../skills/liaisely-usage/references", e.Name()))
		if err != nil {
			t.Fatalf("read repo reference %s: %v", e.Name(), err)
		}
		gb, err := os.ReadFile(filepath.Join(dir, "references", gotRefs[i].Name()))
		if err != nil {
			t.Fatalf("read installed reference %s: %v", gotRefs[i].Name(), err)
		}
		if gotRefs[i].Name() != e.Name() || string(gb) != string(_rb) {
			t.Fatalf("reference %s diverges from the repo copy", e.Name())
		}
	}
}

func TestSkillOutRefusesBadDir(t *testing.T) {
	// --out under an existing file: MkdirAll fails, exit 1, reason on stderr.
	f := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &App{Version: "dev"}
	c := runCaptured(t, func() int { return a.cmdSkill([]string{"--out", filepath.Join(f, "sub")}) })
	if c.code != 1 {
		t.Fatalf("skill --out into an impossible dir: exit %d, want 1", c.code)
	}
	if c.stderr == "" {
		t.Fatal("the failure must say so on stderr")
	}
}

func TestWriteSkillTreeErrorBranches(t *testing.T) {
	data := []byte("---\nname: x\n---\nbody\n")
	good := fstest.MapFS{"liaisely-usage/references/a.md": &fstest.MapFile{Data: []byte("A")}}

	// ReadDir fails: no references directory in the tree.
	if err := writeSkillTree(t.TempDir(), data, "dev", fstest.MapFS{}); err == nil {
		t.Fatal("a tree without references must fail")
	}
	// ReadFile fails: the directory lists, the files do not read.
	if err := writeSkillTree(t.TempDir(), data, "dev", refFailFS{good}); err == nil {
		t.Fatal("an unreadable reference must fail")
	}
	// SKILL.md write fails: the target path is a directory.
	d := t.TempDir()
	if err := os.Mkdir(filepath.Join(d, "SKILL.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeSkillTree(d, data, "dev", good); err == nil {
		t.Fatal("an unwritable SKILL.md must fail")
	}
	// A reference write fails: the target path is a directory.
	d = t.TempDir()
	if err := os.MkdirAll(filepath.Join(d, "references", "a.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeSkillTree(d, data, "dev", good); err == nil {
		t.Fatal("an unwritable reference must fail")
	}
	// MkdirAll fails: the dir path sits under a file.
	f := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeSkillTree(filepath.Join(f, "sub"), data, "dev", good); err == nil {
		t.Fatal("an impossible dir must fail")
	}
}
