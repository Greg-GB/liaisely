// SPDX-License-Identifier: AGPL-3.0-only

// reflex_test.go — U9 (dependency release), U10 (rollup). See plan §25.1.
package logic

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// finish drives a task to done through the normal law (ready → claim → done).
func (e *env) finish(t *testing.T, key, actor string) {
	t.Helper()
	e.move(t, key, "ready", "", actor)
	e.move(t, key, "in_progress", "", actor)
	e.done(t, key, "shipped", actor)
}

// U9 — when a blocker ends, every dependent in the start role whose blockers
// are ALL terminal moves to ready — in the same transaction as the terminal
// move (actor "board", reflex stamped on the event).
func TestU9DependencyRelease(t *testing.T) {
	e := newEnv(t, model.W1Default)
	blocker := e.add(t, "blocker", nil).Key
	dep := e.add(t, "dep", func(s *model.TaskSpec) { s.BlockedBy = []string{blocker} }).Key
	seq0 := e.lastSeq(t)

	e.finish(t, blocker, "alice")

	if got := e.task(t, dep); got.Status != "ready" {
		t.Fatalf("dependent not released: %+v", got)
	}
	evs := e.events(t, seq0)
	var found bool
	for _, ev := range evs {
		if ev.Kind == model.EventTaskMoved && ev.Actor == "board" && ev.Task != nil && *ev.Task == dep {
			if d, ok := ev.Data.(map[string]any); ok && d["reflex"] == "board" && d["from"] == "backlog" && d["to"] == "ready" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("no reflex release event: %+v", evs)
	}
}

// U9 — two blockers: the dependent releases only when the LAST one ends.
func TestU9AllBlockersMustEnd(t *testing.T) {
	e := newEnv(t, model.W1Default)
	b1 := e.add(t, "b1", nil).Key
	b2 := e.add(t, "b2", nil).Key
	dep := e.add(t, "dep", func(s *model.TaskSpec) { s.BlockedBy = []string{b1, b2} }).Key

	e.finish(t, b1, "alice")
	if got := e.task(t, dep); got.Status != "backlog" {
		t.Fatalf("released too early (one blocker still live): %+v", got)
	}
	e.finish(t, b2, "bob")
	if got := e.task(t, dep); got.Status != "ready" {
		t.Fatalf("not released on the last blocker: %+v", got)
	}
}

// U9 — every terminal end counts: a cancelled blocker releases too.
func TestU9CancelledBlockerReleases(t *testing.T) {
	e := newEnv(t, model.W1Default)
	blocker := e.add(t, "blocker", nil).Key
	dep := e.add(t, "dep", func(s *model.TaskSpec) { s.BlockedBy = []string{blocker} }).Key
	e.move(t, blocker, "cancelled", "", "alice")
	if got := e.task(t, dep); got.Status != "ready" {
		t.Fatalf("a cancelled blocker must release: %+v", got)
	}
}

// U9 — the release clears the now-stale blocked_by (LIA-738): a ready row
// carries no live blockage. The field is the current state; the history is
// the event log. A ready row left pointing at done blockers is a field that
// lies.
func TestU9ReleaseClearsBlockedBy(t *testing.T) {
	e := newEnv(t, model.W1Default)
	blocker := e.add(t, "blocker", nil).Key
	dep := e.add(t, "dep", func(s *model.TaskSpec) { s.BlockedBy = []string{blocker} }).Key

	// the field is populated while the blocker is live
	if got := e.task(t, dep).BlockedBy; len(got) != 1 || got[0] != blocker {
		t.Fatalf("pre-release blocked_by: %v", got)
	}

	e.finish(t, blocker, "alice")

	got := e.task(t, dep)
	if got.Status != "ready" {
		t.Fatalf("dependent not released: %+v", got)
	}
	if len(got.BlockedBy) != 0 {
		t.Fatalf("release must clear the now-terminal blocked_by: %v", got.BlockedBy)
	}
}

// U9 — partial blockage (the chosen law, LIA-738): while any blocker is
// live the row is not released and the field is left untouched (no pruning —
// the row is genuinely blocked by the live ones); the field clears only on
// the full release, when it points entirely at terminal rows.
func TestU9PartialBlockageKeepsFieldUntilRelease(t *testing.T) {
	e := newEnv(t, model.W1Default)
	b1 := e.add(t, "b1", nil).Key
	b2 := e.add(t, "b2", nil).Key
	dep := e.add(t, "dep", func(s *model.TaskSpec) { s.BlockedBy = []string{b1, b2} }).Key

	// one blocker ends: the row stays in the start role, the field is
	// untouched (no pruning on a partial release).
	e.finish(t, b1, "alice")
	got := e.task(t, dep)
	if got.Status != "backlog" {
		t.Fatalf("released too early (one blocker still live): %+v", got)
	}
	if len(got.BlockedBy) != 2 {
		t.Fatalf("partial blockage keeps the field intact: %v", got.BlockedBy)
	}

	// the last blocker ends: the row releases and the field clears.
	e.finish(t, b2, "bob")
	got = e.task(t, dep)
	if got.Status != "ready" {
		t.Fatalf("not released on the last blocker: %+v", got)
	}
	if len(got.BlockedBy) != 0 {
		t.Fatalf("release must clear the now-terminal blocked_by: %v", got.BlockedBy)
	}
}

// U10 — rollup: when ALL of a parent's children are terminal, the parent
// completes itself (note "all children done", actor "board") — unless the
// parent is active (its owner finishes the move) or is review-gated with a
// reviewer (only the reviewer may end a gated task); in those cases a
// rollup-ready event fires instead.
func TestU10RollupAuto(t *testing.T) {
	e := newEnv(t, model.W1Default)
	parent := e.add(t, "parent", nil).Key
	child := e.add(t, "child", func(s *model.TaskSpec) { s.Parent = parent }).Key

	e.finish(t, child, "alice")

	got := e.task(t, parent)
	if got.Status != "done" {
		t.Fatalf("parent must roll up: %+v", got)
	}
	if got.UpdatedBy != "board" {
		t.Fatalf("rollup actor: %q", got.UpdatedBy)
	}
	evs := e.events(t, 0)
	var found bool
	for _, ev := range evs {
		if ev.Kind == model.EventTaskMoved && ev.Actor == "board" && ev.Task != nil && *ev.Task == parent {
			if d, ok := ev.Data.(map[string]any); ok && d["note"] == "all children done" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("no rollup event with the 'all children done' note: %+v", evs)
	}
}

// U10 — two children: no rollup after the first, rollup on the last.
func TestU10RollupTwoChildren(t *testing.T) {
	e := newEnv(t, model.W1Default)
	parent := e.add(t, "parent", nil).Key
	c1 := e.add(t, "c1", func(s *model.TaskSpec) { s.Parent = parent }).Key
	c2 := e.add(t, "c2", func(s *model.TaskSpec) { s.Parent = parent }).Key

	e.finish(t, c1, "alice")
	if got := e.task(t, parent); got.Status != "backlog" {
		t.Fatalf("rollup too early: %+v", got)
	}
	e.finish(t, c2, "bob")
	if got := e.task(t, parent); got.Status != "done" {
		t.Fatalf("rollup on the last child: %+v", got)
	}
}

// U10 — active parent: the board must not move it; a rollup-ready event
// (reason parent-active) lands on the parent instead.
func TestU10RollupReadyParentActive(t *testing.T) {
	e := newEnv(t, model.W1Default)
	parent := e.add(t, "parent", nil).Key
	child := e.add(t, "child", func(s *model.TaskSpec) { s.Parent = parent }).Key
	e.move(t, parent, "ready", "", "alice")
	e.move(t, parent, "in_progress", "", "alice")
	seq0 := e.lastSeq(t)

	e.finish(t, child, "bob")

	if got := e.task(t, parent); got.Status != "in_progress" {
		t.Fatalf("an active parent must not be rolled up: %+v", got)
	}
	evs := e.events(t, seq0)
	var found bool
	for _, ev := range evs {
		if ev.Kind == model.EventRollupReady && ev.Actor == "board" {
			if d, ok := ev.Data.(map[string]any); ok && d["reason"] == "parent-active" && d["child"] == child {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("no rollup-ready (parent-active) event: %+v", evs)
	}
}

// U10 — review-gated parent (W2, reviewer set): rollup-ready (reason
// review-gated), never a board move.
func TestU10RollupReadyReviewGated(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	parent := e.add(t, "parent", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
	child := e.add(t, "child", func(s *model.TaskSpec) { s.Parent = parent }).Key
	e.move(t, parent, "ready", "", "dave")
	e.move(t, parent, "in_progress", "", "dave")
	e.move(t, parent, "review", "wip", "dave")
	seq0 := e.lastSeq(t)

	e.finish(t, child, "dave")

	if got := e.task(t, parent); got.Status != "review" {
		t.Fatalf("a review-gated parent must not be rolled up: %+v", got)
	}
	evs := e.events(t, seq0)
	var found bool
	for _, ev := range evs {
		if ev.Kind == model.EventRollupReady && ev.Actor == "board" {
			if d, ok := ev.Data.(map[string]any); ok && d["reason"] == "review-gated" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("no rollup-ready (review-gated) event: %+v", evs)
	}
}

// U10 — a child cannot be hung under a terminal parent.
func TestU10ParentTerminalRefused(t *testing.T) {
	e := newEnv(t, model.W1Default)
	parent := e.add(t, "parent", nil).Key
	e.finish(t, parent, "alice")
	_, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{Title: "child", Parent: parent}, "alice")
	if code := e.code(t, err); code != model.CodeForbiddenTransition {
		t.Fatalf("got %s", code)
	}
}
