// SPDX-License-Identifier: AGPL-3.0-only

// embed_test.go — the embed pins (LIA-213, LIA-916): the embedded
// quickstart and law ARE the files (the binary cannot drift from the
// repo), and the quickstart carries the sections the onboarding resource
// contract requires (the work loop and the error convention).
package docs

import (
	"os"
	"strings"
	"testing"
)

func TestQuickstartEmbedMatchesFile(t *testing.T) {
	onDisk, err := os.ReadFile("quickstart.md")
	if err != nil {
		t.Fatalf("read quickstart.md: %v", err)
	}
	if Quickstart != string(onDisk) {
		t.Fatalf("embedded quickstart drifted from docs/quickstart.md (embedded %d bytes, file %d bytes)", len(Quickstart), len(onDisk))
	}
}

func TestQuickstartCarriesOnboardingContract(t *testing.T) {
	for _, section := range []string{
		"## The work loop",
		"## The error convention",
	} {
		if !strings.Contains(Quickstart, section) {
			t.Errorf("onboarding content lacks %q — the resource serves the work loop and the error convention", section)
		}
	}
}

func TestLawEmbedMatchesFile(t *testing.T) {
	onDisk, err := os.ReadFile("engine-law.md")
	if err != nil {
		t.Fatalf("read engine-law.md: %v", err)
	}
	if Law != string(onDisk) {
		t.Fatalf("embedded law drifted from docs/engine-law.md (embedded %d bytes, file %d bytes)", len(Law), len(onDisk))
	}
}

func TestLawCarriesResourceContract(t *testing.T) {
	for _, section := range []string{
		"## Roles",
		"## The law in one pass",
	} {
		if !strings.Contains(Law, section) {
			t.Errorf("law content lacks %q — the liaisely://law resource serves the full transition law", section)
		}
	}
}
