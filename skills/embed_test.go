// SPDX-License-Identifier: AGPL-3.0-only

package skills

import (
	"io/fs"
	"os"
	"testing"
)

// TestUsageMatchesRepoFile — the embed IS the copy: it must serve the
// skill file byte for byte, frontmatter included (LIA-216). A drift
// between the binary and the repo copy would install a skill the repo
// never reviewed.
func TestUsageMatchesRepoFile(t *testing.T) {
	got, err := Usage()
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("Usage returned zero bytes — the embed source is missing")
	}
	want, err := os.ReadFile("liaisely-usage/SKILL.md")
	if err != nil {
		t.Fatalf("read repo copy: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("embed diverges from the repo copy (%d vs %d bytes)", len(got), len(want))
	}
	if len(got) < 2 || got[0] != '-' {
		t.Fatalf("skill must start with the YAML frontmatter delimiter, got %q", got[:1])
	}
}

// TestUsageFSMatchesRepoTree — the embed IS the copy, tree and all:
// every file under liaisely-usage/ (SKILL.md + references/) must match
// the repo byte for byte. A drift would install a skill the repo never
// reviewed.
func TestUsageFSMatchesRepoTree(t *testing.T) {
	fsys := UsageFS()
	err := fs.WalkDir(fsys, "liaisely-usage", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		got, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		want, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if string(got) != string(want) {
			t.Errorf("embed diverges from the repo copy at %s (%d vs %d bytes)", p, len(got), len(want))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the embedded tree: %v", err)
	}
}
