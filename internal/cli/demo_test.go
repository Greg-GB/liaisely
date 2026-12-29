// SPDX-License-Identifier: AGPL-3.0-only

// demo_test.go — init --demo (M12, LIA-215): the opt-in seeded hello task.
// The default init stays clean (no demo data by default); with the flag
// exactly one task is seeded, in the start-to-ready role, with the
// onboarding pointer in its description — asserted field-by-field (a
// fixture, not an eyeball), through the real binary.
package cli_test

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestInitDemoSeedsOneHelloTask(t *testing.T) {
	db := filepath.Join(t.TempDir(), "demo.db")
	runOK(t, nil, nil, "init", "--db", db, "--demo")

	var page struct {
		Items []map[string]any `json:"items"`
	}
	runOK(t, nil, &page, "task", "list", "--db", db)
	if len(page.Items) != 1 {
		t.Fatalf("init --demo: %d tasks, want exactly one: %+v", len(page.Items), page.Items)
	}
	tk := page.Items[0]
	if got := tk["key"]; got != "LIA-1" {
		t.Errorf("key = %v, want LIA-1 (the board's prefix + first number)", got)
	}
	if got := tk["status"]; got != "ready" {
		t.Errorf("status = %v, want ready (the start-to-ready role)", got)
	}
	if got := tk["title"]; got != "Hello from Liaisely — claim me" {
		t.Errorf("title = %v, want the hello title", got)
	}
	desc, _ := tk["description"].(string)
	for _, want := range []string{
		"docs/quickstart.md",
		"onboarding resource",
		"comment on this task",
		"then close me with the done command",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("description missing %q: %q", want, desc)
		}
	}
	if got := tk["priority"]; got != float64(2) {
		t.Errorf("priority = %v, want 2", got)
	}
	if got := tk["assignee"]; got != "" {
		t.Errorf("assignee = %v, want unassigned (claimable)", got)
	}
	if bb, ok := tk["blocked_by"].([]any); !ok || len(bb) != 0 {
		t.Errorf("blocked_by = %v, want an empty list", tk["blocked_by"])
	}
}

func TestInitDefaultStaysClean(t *testing.T) {
	db := filepath.Join(t.TempDir(), "clean.db")
	runOK(t, nil, nil, "init", "--db", db)
	var page struct {
		Items []map[string]any `json:"items"`
	}
	runOK(t, nil, &page, "task", "list", "--db", db)
	if len(page.Items) != 0 {
		t.Fatalf("default init: %d tasks, want none (no demo data by default)", len(page.Items))
	}
}
