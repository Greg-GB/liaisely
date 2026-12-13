// SPDX-License-Identifier: AGPL-3.0-only

package skills

import (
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
