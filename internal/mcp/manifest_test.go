// SPDX-License-Identifier: AGPL-3.0-only

// manifest_test.go — the manifest pin (M13, LIA-346): ToolNames() is
// DERIVED from the registration (every addTools call site records its
// name), so this test pins what derivation cannot catch on its own: no
// duplicate registration, and the exact name set (the same 27 names the
// stdio contract test pins through a real MCP client — if a tool is
// dropped from tools.go, BOTH tests go red, each from its own side).
package mcp

import (
	"sort"
	"testing"
)

func TestToolNames(t *testing.T) {
	h := New(nil, "", "", "test", nil)
	h.Server() // the manifest route may be the first request; build now

	names := h.ToolNames()
	want := []string{
		"ask", "attention", "board_export", "board_list", "board_stats", "board_workflow",
		"doc_create", "doc_delete", "doc_get", "doc_list", "doc_search", "doc_transfer", "doc_update",
		"event_wait", "health", "note_get", "note_list", "summary", "task_approve", "task_brief", "task_claim", "task_comment",
		"task_comments", "task_create", "task_done", "task_get", "task_handover",
		"task_list", "task_move", "task_patch", "task_pr_report", "task_reject", "task_release",
		"task_search", "task_subtree_move", "task_unblock", "who",
	}
	got := append([]string{}, names...)
	sort.Strings(got)
	if len(got) != len(want) {
		t.Fatalf("tool count: got %d (%v), want %d", len(got), got, len(want))
	}
	seen := map[string]bool{}
	for _, n := range names {
		if seen[n] {
			t.Fatalf("duplicate registration: %s", n)
		}
		seen[n] = true
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("tool names differ:\ngot  %v\nwant %v", got, want)
		}
	}
	// ToolNames is idempotent (the server build is once-guarded): a
	// second call returns the same list, not a doubled one.
	if again := h.ToolNames(); len(again) != len(names) {
		t.Fatalf("second ToolNames call: got %d names, want %d", len(again), len(names))
	}
}
