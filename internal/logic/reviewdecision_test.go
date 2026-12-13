// SPDX-License-Identifier: AGPL-3.0-only

// reviewdecision_test.go — the review-decision record's engine-side law
// (the review-rules rollout, R1; LIA-724, docs/review-rules.md):
//
//   - a valid decision writes the field (one version bump, the writing
//     principal's attribution, the get AND the list surface) plus one
//     review-decision event;
//   - the no-churn law: an identical decision (class + reviewer +
//     reason + rule) writes nothing — no bump, no event;
//   - the validation law: an open class, a missing reviewer (the
//     agent/human classes), a reviewer on the none class, and a missing
//     reason are all refused at the write;
//   - the terminal law: a terminal row carries no decision (NOT_READY);
//     a clear on a terminal row is a no-op; a decision recorded before
//     the row ends STAYS (the record is the audit);
//   - the clear: a row with a decision clears (the field nils, one
//     cleared event, one bump); an empty row's clear writes nothing.
package logic

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// decCode is the error-code reader (the named refusal's code).
func decCode(t *testing.T, err error) string {
	t.Helper()
	me, ok := err.(*model.Error)
	if !ok {
		t.Fatalf("error is not a model.Error: %v", err)
	}
	return me.Code
}

func TestRecordReviewDecisionLaw(t *testing.T) {
	e := newAutoEnv(t)

	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if st.Task.ReviewDecision != nil {
		t.Fatalf("a fresh row carries a decision: %+v", st.Task.ReviewDecision)
	}
	v0 := st.Task.Version

	// The validation law (the refusals, before any write).
	if err := e.core.RecordReviewDecision(e.ctx, e.board, e.task,
		model.ReviewDecision{Class: "vibe", Reason: "x"}, "board"); err == nil {
		t.Fatal("an open class must be refused")
	} else if c := decCode(t, err); c != model.CodeBadRequest {
		t.Fatalf("open class code = %s, want BAD_REQUEST", c)
	}
	if err := e.core.RecordReviewDecision(e.ctx, e.board, e.task,
		model.ReviewDecision{Class: "agent", Reason: "big"}, "board"); err == nil {
		t.Fatal("an agent-class decision without a reviewer must be refused")
	}
	if err := e.core.RecordReviewDecision(e.ctx, e.board, e.task,
		model.ReviewDecision{Class: "human", Reviewer: "owner"}, "board"); err == nil {
		t.Fatal("a decision without a reason must be refused")
	}
	if err := e.core.RecordReviewDecision(e.ctx, e.board, e.task,
		model.ReviewDecision{Class: "none", Reviewer: "a1", Reason: "x"}, "board"); err == nil {
		t.Fatal("a reviewer on the none class must be refused")
	}
	// No write happened: the row is untouched.
	if st, _ = e.core.GetTask(e.ctx, e.board, e.task, ""); st.Task.Version != v0 || st.Task.ReviewDecision != nil {
		t.Fatalf("refused decisions must write nothing: version=%d decision=%+v", st.Task.Version, st.Task.ReviewDecision)
	}

	// A valid decision is a row change: one bump, the setter's
	// attribution, the field on the get surface.
	d := model.ReviewDecision{Class: "agent", Reviewer: "a2", Reason: "the diff touches the engine core", Rule: "engine-core"}
	if err := e.core.RecordReviewDecision(e.ctx, e.board, e.task, d, "board"); err != nil {
		t.Fatalf("record: %v", err)
	}
	st, err = e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if st.Task.ReviewDecision == nil || st.Task.ReviewDecision.Class != "agent" ||
		st.Task.ReviewDecision.Reviewer != "a2" || st.Task.ReviewDecision.Reason != d.Reason ||
		st.Task.ReviewDecision.Rule != "engine-core" || st.Task.ReviewDecision.DecidedBy != "board" {
		t.Fatalf("record = %+v, want the decision", st.Task.ReviewDecision)
	}
	if st.Task.Version != v0+1 {
		t.Fatalf("version = %d, want %d (one bump for the change)", st.Task.Version, v0+1)
	}
	if st.Task.UpdatedBy != "board" {
		t.Fatalf("updated_by = %q, want the writing principal", st.Task.UpdatedBy)
	}

	// The list surface carries the field too (the board page's read).
	page, err := e.core.ListTasks(e.ctx, e.board, model.TaskFilter{}, 50, 0)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	for _, it := range page.Items {
		if it.Key == e.task && (it.ReviewDecision == nil || it.ReviewDecision.Class != "agent") {
			t.Fatalf("list item decision = %+v, want the recorded decision", it.ReviewDecision)
		}
	}

	// One review-decision event (board actor, the full data).
	events, err := e.core.EventsSnapshot(e.ctx, model.EventFilter{Board: e.board, Task: e.task, Kind: string(model.EventReviewDecision), Tail: 10})
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events.Items) != 1 {
		t.Fatalf("events = %d, want 1", len(events.Items))
	}
	ev := events.Items[0]
	if ev.Actor != "board" {
		t.Fatalf("event actor = %q, want board", ev.Actor)
	}
	m, _ := ev.Data.(map[string]any)
	if m["class"] != "agent" || m["reviewer"] != "a2" || m["reason"] != d.Reason || m["rule"] != "engine-core" {
		t.Fatalf("event data = %#v, want class/reviewer/reason/rule", m)
	}

	// The no-churn law: an identical decision (same substance, a later
	// moment, the same setter) writes nothing — no bump, no event.
	if err := e.core.RecordReviewDecision(e.ctx, e.board, e.task, d, "board"); err != nil {
		t.Fatalf("record (identical): %v", err)
	}
	if st, _ = e.core.GetTask(e.ctx, e.board, e.task, ""); st.Task.Version != v0+1 {
		t.Fatalf("no-churn violated: version = %d, want %d", st.Task.Version, v0+1)
	}
	if events, _ = e.core.EventsSnapshot(e.ctx, model.EventFilter{Board: e.board, Task: e.task, Kind: string(model.EventReviewDecision), Tail: 10}); len(events.Items) != 1 {
		t.Fatalf("no-churn violated: events = %d, want 1", len(events.Items))
	}

	// A changed reason is a new decision: one more bump, one more event.
	d2 := d
	d2.Reason = "the diff touches the engine core (re-asserted)"
	if err := e.core.RecordReviewDecision(e.ctx, e.board, e.task, d2, "board"); err != nil {
		t.Fatalf("record (changed): %v", err)
	}
	if st, _ = e.core.GetTask(e.ctx, e.board, e.task, ""); st.Task.Version != v0+2 || st.Task.ReviewDecision.Reason != d2.Reason {
		t.Fatalf("changed decision: version=%d reason=%q", st.Task.Version, st.Task.ReviewDecision.Reason)
	}

	// The clear: the field nils, one cleared event, one bump.
	if err := e.core.ClearReviewDecision(e.ctx, e.board, e.task, "board"); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if st, _ = e.core.GetTask(e.ctx, e.board, e.task, ""); st.Task.ReviewDecision != nil || st.Task.Version != v0+3 {
		t.Fatalf("after clear: decision=%+v version=%d", st.Task.ReviewDecision, st.Task.Version)
	}
	if events, _ = e.core.EventsSnapshot(e.ctx, model.EventFilter{Board: e.board, Task: e.task, Kind: string(model.EventReviewDecision), Tail: 10}); len(events.Items) != 3 {
		t.Fatalf("events after clear = %d, want 3", len(events.Items))
	} else if m, _ := events.Items[2].Data.(map[string]any); m["cleared"] != true {
		t.Fatalf("clear event data = %#v, want cleared:true", events.Items[2].Data)
	}

	// The empty clear writes nothing (no bump, no event).
	if err := e.core.ClearReviewDecision(e.ctx, e.board, e.task, "board"); err != nil {
		t.Fatalf("clear (empty): %v", err)
	}
	if st, _ = e.core.GetTask(e.ctx, e.board, e.task, ""); st.Task.Version != v0+3 {
		t.Fatalf("empty clear must write nothing: version = %d", st.Task.Version)
	}
	if events, _ = e.core.EventsSnapshot(e.ctx, model.EventFilter{Board: e.board, Task: e.task, Kind: string(model.EventReviewDecision), Tail: 10}); len(events.Items) != 3 {
		t.Fatalf("empty clear events = %d, want 3", len(events.Items))
	}
}

// TestReviewDecisionTerminalLaw — a terminal row carries no decision
// (the gate is gone): a decision on a terminal row is NOT_READY, a
// clear on one is a no-op, and a decision recorded before the row ends
// STAYS on the row (the record is the audit of how the row was gated).
func TestReviewDecisionTerminalLaw(t *testing.T) {
	e := newAutoEnv(t)

	d := model.ReviewDecision{Class: "human", Reviewer: "owner", Reason: "sensitive path: the gate definitions"}
	if err := e.core.RecordReviewDecision(e.ctx, e.board, e.task, d, "board"); err != nil {
		t.Fatalf("record: %v", err)
	}

	// The row ends: the record stays (the audit).
	if _, err := e.core.MoveTask(e.ctx, e.board, e.task, "cancelled", "", nil, "setup"); err != nil {
		t.Fatalf("move to cancelled: %v", err)
	}
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if st.Task.ReviewDecision == nil || st.Task.ReviewDecision.Class != "human" {
		t.Fatalf("a terminal row must keep its decision (the audit): %+v", st.Task.ReviewDecision)
	}

	// A decision on a terminal row is refused.
	if err := e.core.RecordReviewDecision(e.ctx, e.board, e.task,
		model.ReviewDecision{Class: "agent", Reviewer: "a1", Reason: "late"}, "board"); err == nil {
		t.Fatal("a decision on a terminal row must be refused")
	} else if c := decCode(t, err); c != model.CodeNotReady {
		t.Fatalf("terminal code = %s, want NOT_READY", c)
	}

	// A clear on a terminal row is a no-op (nothing to clear; the
	// audit stands).
	if err := e.core.ClearReviewDecision(e.ctx, e.board, e.task, "board"); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if st, _ = e.core.GetTask(e.ctx, e.board, e.task, ""); st.Task.ReviewDecision == nil {
		t.Fatal("a terminal clear must not erase the record")
	}
}
