// SPDX-License-Identifier: AGPL-3.0-only

// envelope_test.go — the face's wire law, pinned: every MUTATION tool's
// result envelope is asserted against its top-level JSON key set, and the
// registered tool set is pinned against the declaration table — a tool
// added without a declaration, or a mutation result whose shape drifts, is
// a red test, not a discovery.
//
// The surface battery (surface_battery_test.go) proves every handler runs
// against a real engine; this file pins WHAT the wire carries. The
// lifecycle mirrors the battery's (proven against the same seeded
// surface), with an envelope assertion at every step.
package mcp_test

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
)

// topKeys returns the sorted top-level JSON keys of a result text.
func topKeys(t *testing.T, text string) []string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatalf("result is not valid JSON: %v\n%s", err, text)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// wantEnv asserts a tool result's top-level key set is exactly want.
func wantEnv(t *testing.T, name, text string, want ...string) {
	t.Helper()
	got := topKeys(t, text)
	gs, ws := strings.Join(got, ","), strings.Join(want, ",")
	if gs != ws {
		t.Fatalf("%s envelope: got {%s}, want {%s}\n%s", name, gs, ws, text)
	}
}

// surfaceKinds declares every registered tool and its result kind — the
// coverage law: tools/list must equal this set, so a tool added without a
// declaration is a red test. Kind "task" results carry the task under the
// "task" key (the face's envelope). The task-family tools (the mutations,
// claim, subtree move, comment, pr report, task_get) are DRIVEN and their
// envelopes asserted in TestEnvelopePinned; the pure reads are declared
// here (the battery drives them).
var surfaceKinds = map[string]string{
	// the task mutations — the {"task": {...}} envelope
	"task_create":   "task",
	"task_done":     "task",
	"task_handover": "task",
	"task_move":     "task",
	"task_patch":    "task",
	"task_release":  "task",
	"task_unblock":  "task",
	"task_approve":  "task",
	"task_reject":   "task",
	// claim adds held to the task
	"task_claim": "claim",
	// subtree move reports per-row
	"task_subtree_move": "report",
	// comment / pr report are bare objects
	"task_comment":   "comment",
	"task_pr_report": "prfact",
	// task_get is the context pack
	"task_get": "pack",
	// the pure reads (battery-driven; declared for the coverage law)
	"ask": "read", "attention": "read", "board_export": "read",
	"board_list": "read", "board_stats": "read", "board_workflow": "read",
	"doc_create": "read", "doc_delete": "read", "doc_get": "read",
	"doc_list": "read", "doc_search": "read", "doc_transfer": "read",
	"doc_update": "read", "event_wait": "read", "summary": "read",
	"health":   "read",
	"note_get": "read", "note_list": "read",
	"task_brief": "read", "task_comments": "read", "task_list": "read",
	"task_search": "read", "who": "read",
}

// TestEnvelopePinned — the mutation-envelope law end to end: the coverage
// assertion (tools/list == the declaration), then the work loop with every
// mutation tool's result envelope pinned.
func TestEnvelopePinned(t *testing.T) {
	s := newSurface(t)

	// --- the coverage law: tools/list == the declaration table
	tr := s.rpc("tools/list", map[string]any{})
	tools, _ := tr["tools"].([]any)
	var names []string
	for _, tl := range tools {
		m, _ := tl.(map[string]any)
		name, _ := m["name"].(string)
		names = append(names, name)
	}
	sort.Strings(names)
	var declared []string
	for name := range surfaceKinds {
		declared = append(declared, name)
	}
	sort.Strings(declared)
	if strings.Join(names, ",") != strings.Join(declared, ",") {
		t.Fatalf("tool surface drifted from the declaration table:\n got %v\nwant %v\n(a new tool must be declared in surfaceKinds AND its envelope pinned)", names, declared)
	}

	// --- create → {"task"}
	c1 := s.okText("task_create", map[string]any{"title": "envelope c1"})
	wantEnv(t, "task_create", c1, "task")
	k1 := keyOf(c1)

	// --- move → {"task"}
	wantEnv(t, "task_move", s.okText("task_move",
		map[string]any{"key": k1, "to": "ready", "note": "queue"}), "task")

	// --- comment → the comment object (bare, not enveloped)
	wantEnv(t, "task_comment", s.okText("task_comment",
		map[string]any{"key": k1, "body": "a comment"}),
		"author", "body", "comment_seq", "created_at", "id", "task")

	// --- task_get → the context pack; patch → {"task"} (if_version law)
	got := s.okText("task_get", map[string]any{"key": k1})
	wantEnv(t, "task_get", got, "activity", "comments", "pr_facts", "task")
	wantEnv(t, "task_patch", s.okText("task_patch",
		map[string]any{"key": k1, "priority": 1, "if_version": versionOf(got)}), "task")

	// --- claim → {"task","held"}; release → {"task"}
	cl := s.okText("task_claim", map[string]any{"agent": "env"})
	wantEnv(t, "task_claim", cl, "held", "task")
	wantEnv(t, "task_release", s.okText("task_release",
		map[string]any{"key": keyOf(cl), "note": "pool", "agent": "env"}), "task")

	// --- block + unblock → {"task"}
	wantEnv(t, "task_move", s.okText("task_move",
		map[string]any{"key": "W1-3", "to": "blocked", "note": "waiting"}), "task")
	wantEnv(t, "task_unblock", s.okText("task_unblock",
		map[string]any{"key": "W1-3", "note": "cleared"}), "task")

	// --- handover → {"task"} (env is not W1-2's assignee)
	wantEnv(t, "task_handover", s.okText("task_handover",
		map[string]any{"key": "W1-2", "to": "env", "note": "taking over", "agent": "env"}), "task")

	// --- subtree move → the per-row report
	wantEnv(t, "task_subtree_move", s.okText("task_subtree_move",
		map[string]any{"key": k1, "to": "blocked", "note": "parked", "agent": "op"}),
		"board", "refused", "root", "rows", "succeeded", "to")

	// --- the review gate: claim → review → reject → review → approve
	cl2 := s.okText("task_claim", map[string]any{"agent": "env"})
	wantEnv(t, "task_claim", cl2, "held", "task")
	k2 := keyOf(cl2)
	wantEnv(t, "task_move", s.okText("task_move",
		map[string]any{"key": k2, "to": "review", "note": "ready for review", "agent": "env"}), "task")
	wantEnv(t, "task_reject", s.okText("task_reject",
		map[string]any{"key": k2, "note": "fix the flake", "agent": "rev"}), "task")
	wantEnv(t, "task_move", s.okText("task_move",
		map[string]any{"key": k2, "to": "review", "note": "fixed", "agent": "env"}), "task")
	wantEnv(t, "task_approve", s.okText("task_approve",
		map[string]any{"key": k2, "note": "ship it", "agent": "rev"}), "task")

	// --- done: create, queue, claim, finish
	c3 := s.okText("task_create", map[string]any{"title": "envelope c3"})
	wantEnv(t, "task_create", c3, "task")
	wantEnv(t, "task_move", s.okText("task_move",
		map[string]any{"key": keyOf(c3), "to": "ready", "note": "queue"}), "task")
	cl3 := s.okText("task_claim", map[string]any{"agent": "env"})
	wantEnv(t, "task_claim", cl3, "held", "task")
	wantEnv(t, "task_done", s.okText("task_done",
		map[string]any{"key": keyOf(cl3), "note": "the work is done", "agent": "env"}), "task")

	// --- pr report → the PR fact object (a state report)
	wantEnv(t, "task_pr_report", s.okText("task_pr_report", map[string]any{
		"key": "W1-1", "pr": "42", "state": "merged",
		"merged_at": "2026-11-27T00:00:00Z", "merge_commit": "abc123",
	}), "last_reported", "merge_commit", "merged_at", "pr", "reported_by", "state", "task")
}
