// SPDX-License-Identifier: AGPL-3.0-only

// why_test.go — the decision-trace composer's law (the review-rules
// rollout, R1; LIA-724, docs/review-rules.md): the closed set
// admits exactly the decision-relevant kinds (a step without a summary
// is unrepresentable; a kind outside the set is skipped), the order is
// the board's total order (seq), and the decision line renders the
// class, the named reviewer, the reason, the rule, and the setter —
// including the clear's retraction line.
package why

import (
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

func ev(seq int64, kind model.EventKind, actor string, data map[string]any) model.Event {
	return model.Event{
		Seq:   seq,
		At:    time.Unix(1700000000+seq, 0).UTC(),
		Board: "t",
		Kind:  kind,
		Actor: actor,
		Data:  data,
	}
}

func summaries(ts []model.TraceStep) []string {
	out := make([]string, len(ts))
	for i, s := range ts {
		out[i] = s.Summary
	}
	return out
}

func TestComposeClosedSetAndOrder(t *testing.T) {
	events := []model.Event{
		ev(3, model.EventMentioned, "board", map[string]any{"at": "a1"}), // outside the set: skipped
		ev(1, model.EventTaskCreated, "pi", nil),
		ev(5, model.EventCommented, "a1", map[string]any{"comment_id": 1}), // outside the set: skipped
		ev(2, model.EventReviewDecision, "board", map[string]any{
			"class": "agent", "reviewer": "opencode",
			"reason": "engine core touch", "rule": "engine-core", "decided_by": "board",
		}),
		ev(4, model.EventClaimed, "pi", nil),
	}
	tr := Compose("T-1", nil, events)
	if len(tr.Trace) != 3 {
		t.Fatalf("trace = %d steps, want 3 (the two off-set kinds skip): %+v", len(tr.Trace), tr.Trace)
	}
	// The board's total order: created(1), decision(2), claimed(4).
	if tr.Trace[0].Kind != "task-created" || tr.Trace[1].Kind != "review-decision" || tr.Trace[2].Kind != "claimed" {
		t.Fatalf("order = %v", summaries(tr.Trace))
	}
}

func TestComposeDecisionLine(t *testing.T) {
	d := &model.ReviewDecision{
		Class: "human", Reviewer: "owner", Reason: "sensitive path",
		Rule: "sensitive-path", DecidedAt: time.Unix(1700000002, 0).UTC(), DecidedBy: "board",
	}
	events := []model.Event{
		ev(1, model.EventTaskCreated, "pi", nil),
		ev(2, model.EventReviewDecision, "board", map[string]any{
			"class": "human", "reviewer": "owner",
			"reason": "sensitive path", "rule": "sensitive-path", "decided_by": "board",
		}),
	}
	tr := Compose("T-2", d, events)
	if tr.Decision == nil || tr.Decision.Class != "human" {
		t.Fatalf("decision = %+v, want the current decision", tr.Decision)
	}
	want := "decision: human (owner) — sensitive path [rule: sensitive-path] (by board)"
	if tr.Trace[1].Summary != want {
		t.Fatalf("decision line = %q, want %q", tr.Trace[1].Summary, want)
	}
}

func TestComposeClearLine(t *testing.T) {
	events := []model.Event{
		ev(1, model.EventReviewDecision, "board", map[string]any{
			"class": "agent", "reviewer": "a2", "reason": "big diff", "decided_by": "board",
		}),
		ev(2, model.EventReviewDecision, "board", map[string]any{"cleared": true}),
	}
	tr := Compose("T-3", nil, events)
	if tr.Trace[0].Summary != "decision: agent (a2) — big diff (by board)" {
		t.Fatalf("first line = %q", tr.Trace[0].Summary)
	}
	if tr.Trace[1].Summary != "decision cleared (by board)" {
		t.Fatalf("clear line = %q, want the retraction", tr.Trace[1].Summary)
	}
}

func TestComposeFullStory(t *testing.T) {
	events := []model.Event{
		ev(1, model.EventTaskCreated, "pi", nil),
		ev(2, model.EventClaimed, "pi", nil),
		ev(3, model.EventPRFact, "board", map[string]any{"pr": "42", "state": "opened"}),
		ev(4, model.EventGateRefusal, "board-merge", map[string]any{"pr": "42", "reason": "sensitive-paths"}),
		ev(5, model.EventAutoMerge, "board-merge", map[string]any{"pr": "42"}),
		ev(6, model.EventAutoMergeFailed, "board-merge", map[string]any{"pr": "42", "class": "conflict"}),
		ev(7, model.EventBuildBroken, "board-poller", map[string]any{"pr": "42", "merge_commit": "abc1234"}),
		ev(8, model.EventBuildClean, "board-poller", map[string]any{"pr": "42", "merge_commit": "abc1234"}),
		ev(9, model.EventTaskHandover, "pi", map[string]any{"from": "pi", "to": "a2"}),
		ev(10, model.EventApproved, "a2", map[string]any{"to": "done"}),
		ev(11, model.EventTaskMoved, "a2", map[string]any{"from": "review", "to": "done"}),
	}
	tr := Compose("T-4", nil, events)
	want := []string{
		"created (by pi)",
		"claimed by pi",
		"PR 42 opened",
		"auto-merge refused: sensitive-paths (PR 42)",
		"auto-merged (PR 42)",
		"auto-merge failed (conflict)",
		"post-merge build check: RED (42)",
		"post-merge build check: green (42)",
		"handover pi → a2",
		"approved by a2",
		"moved review → done",
	}
	if len(tr.Trace) != len(want) {
		t.Fatalf("trace = %d steps, want %d: %v", len(tr.Trace), len(want), summaries(tr.Trace))
	}
	for i := range want {
		if tr.Trace[i].Summary != want[i] {
			t.Fatalf("step %d = %q, want %q", i, tr.Trace[i].Summary, want[i])
		}
	}
}

func TestComposeEmpty(t *testing.T) {
	tr := Compose("T-5", nil, nil)
	if tr.Task != "T-5" || tr.Decision != nil || len(tr.Trace) != 0 {
		t.Fatalf("empty trace = %+v", tr)
	}
}
