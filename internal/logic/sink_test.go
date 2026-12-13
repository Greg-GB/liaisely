// SPDX-License-Identifier: AGPL-3.0-only

// sink_test.go — LIA-32: the post-commit event sink. Every committed
// activity-log entry must reach the sink exactly once, in seq order, with
// the narrative fields extracted (task key resolved, from/to/note from the
// payload) — and nothing else: no pre-commit phantoms, no duplicates, no
// consumer-side truncation (the engine passes the full note).
package logic

import (
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// recordingSink captures EventRecords in arrival order.
type recordingSink struct {
	recs []EventRecord
}

func (s *recordingSink) OnEvent(r EventRecord) { s.recs = append(s.recs, r) }

func TestEventSink_Lifecycle(t *testing.T) {
	e := newEnv(t, model.W1Default)
	sink := &recordingSink{}
	e.core.SetEventSink(sink)

	// A board-level event, after the sink is installed (newEnv's own
	// board creation precedes it and must not replay).
	if _, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: "b2", Name: "b2", Prefix: "B", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create b2: %v", err)
	}

	t1 := e.add(t, "The task", nil)
	e.move(t, t1.Key, "ready", "", "alice")
	e.claim(t, "alice")
	if _, err := e.core.AddComment(e.ctx(), e.board, t1.Key, "a comment body", "", "alice"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	longNote := strings.Repeat("x", 500)
	e.done(t, t1.Key, longNote, "alice")

	// One record per committed event, nothing more: board-created (b2),
	// task-created, task-moved (→ready), claimed, commented,
	// task-moved (→done).
	recs := sink.recs
	if len(recs) != 6 {
		t.Fatalf("got %d records, want 6: %+v", len(recs), recs)
	}
	for i := 1; i < len(recs); i++ {
		if recs[i].Seq <= recs[i-1].Seq {
			t.Fatalf("record %d: seq not increasing (%d after %d)", i, recs[i].Seq, recs[i-1].Seq)
		}
	}

	want := []struct {
		kind, board, task, actor, from, to, note string
	}{
		{"board-created", "b2", "", "setup", "", "", ""},
		{"task-created", e.board, t1.Key, "setup", "", "", ""},
		{"task-moved", e.board, t1.Key, "alice", "backlog", "ready", ""},
		// Claim is a move (ready → in_progress), so it carries from/to.
		{"claimed", e.board, t1.Key, "alice", "ready", "in_progress", ""},
		{"commented", e.board, t1.Key, "alice", "", "", ""},
		{"task-moved", e.board, t1.Key, "alice", "in_progress", "done", longNote},
	}
	for i, w := range want {
		r := recs[i]
		if r.Kind != w.kind || r.Board != w.board || r.Task != w.task ||
			r.Actor != w.actor || r.From != w.from || r.To != w.to || r.Note != w.note {
			t.Errorf("record %d (%s): got {%s %s/%s actor=%s %s→%s note=%q}, want {%s %s/%s actor=%s %s→%s note=%q}",
				i, w.kind, r.Kind, r.Board, r.Task, r.Actor, r.From, r.To, truncateForLog(r.Note, 40),
				w.kind, w.board, w.task, w.actor, w.from, w.to, truncateForLog(w.note, 40))
		}
	}
	// The engine passes the FULL note — truncation is the consumer's call.
	if recs[5].Note != longNote {
		t.Errorf("done-note truncated in the engine: %d runes, want %d", len(recs[5].Note), len(longNote))
	}
	// Every record carries a timestamp (the fake clock's now).
	for i, r := range recs {
		if r.At.IsZero() {
			t.Errorf("record %d: zero timestamp", i)
		}
	}
}

// truncateForLog shortens a value for test failure output only.
func truncateForLog(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
