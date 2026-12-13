// SPDX-License-Identifier: AGPL-3.0-only

// reject_test.go — LIA-264: the mutation-rejected event. The three
// 409-class codes (VERSION_CONFLICT, FORBIDDEN_TRANSITION, NOT_READY)
// write a durable row in the same pass as the refusal, rate-capped at
// one per (board, actor, task, code) per 60s; every other error class
// writes nothing.
package logic

import (
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// recObs is the recording observer for the counter criterion: the event
// counter (lia_events_total) increments per kind, and only when a row is
// written — a suppressed repeat must not count.
type recObs struct {
	kinds []string
}

func (r *recObs) OnClaim(board, agent string) {}
func (r *recObs) OnTransition(a, f, t string) {}
func (r *recObs) OnEvent(kind string)         { r.kinds = append(r.kinds, kind) }
func (r *recObs) OnMention(agent string)      {}
func (r *recObs) count(kind string) int {
	n := 0
	for _, k := range r.kinds {
		if k == kind {
			n++
		}
	}
	return n
}

// rejectedEvents returns the mutation-rejected rows on the test board.
func (e *env) rejectedEvents(t *testing.T) []model.Event {
	t.Helper()
	var out []model.Event
	for _, ev := range e.events(t, 0) {
		if ev.Kind == model.EventMutationRejected {
			out = append(out, ev)
		}
	}
	return out
}

func mustRejectData(t *testing.T, ev model.Event) (attempted, code string) {
	t.Helper()
	data, ok := ev.Data.(map[string]any)
	if !ok {
		t.Fatalf("event data is %T, want object", ev.Data)
	}
	a, _ := data["attempted"].(string)
	c, _ := data["code"].(string)
	return a, c
}

// U-264.1 — a stale-version move writes exactly the event; the retry storm
// inside the window is suppressed; after the window the same key writes
// again. The observer counts each write and nothing else.
func TestMutationRejectedVersionConflict(t *testing.T) {
	e := newEnv(t, model.W1Default)
	obs := &recObs{}
	e.core.SetObserver(obs)

	key := e.add(t, "conflict", nil).Key // backlog, version 1
	one := 1

	// A real move bumps the version; the same if_version is now stale.
	e.move(t, key, "ready", "", "a")
	staleMove := func(actor string) {
		t.Helper()
		_, err := e.core.MoveTask(e.ctx(), e.board, key, "in_progress", "", &one, actor)
		if err == nil {
			t.Fatalf("stale move by %s: want VERSION_CONFLICT, got nil", actor)
		}
		me, ok := model.As(err)
		if !ok || me.Code != model.CodeVersionConflict {
			t.Fatalf("stale move by %s: want VERSION_CONFLICT, got %v", actor, err)
		}
	}

	// Three refusals in a row: one row, not three.
	staleMove("a")
	staleMove("a")
	staleMove("a")
	evs := e.rejectedEvents(t)
	if len(evs) != 1 {
		t.Fatalf("want 1 mutation-rejected event after 3 refusals, got %d", len(evs))
	}
	ev := evs[0]
	if ev.Actor != "a" || ev.Task == nil || *ev.Task != key {
		t.Fatalf("event actor=%q task=%v, want a/%s", ev.Actor, ev.Task, key)
	}
	attempted, code := mustRejectData(t, ev)
	if attempted != "move -> in_progress" || code != model.CodeVersionConflict {
		t.Fatalf("data = {attempted:%q code:%q}, want {move -> in_progress VERSION_CONFLICT}", attempted, code)
	}
	if got := obs.count("mutation-rejected"); got != 1 {
		t.Fatalf("observer counted %d mutation-rejected events, want 1", got)
	}

	// After the window the same key writes again.
	e.clock.advance(time.Minute)
	staleMove("a")
	if got := len(e.rejectedEvents(t)); got != 2 {
		t.Fatalf("want 2 rows after the window passes, got %d", got)
	}
	if got := obs.count("mutation-rejected"); got != 2 {
		t.Fatalf("observer counted %d writes, want 2", got)
	}

	// The cap is per identity: a different actor, same stale version,
	// same instant, still gets its row.
	staleMove("b")
	if got := len(e.rejectedEvents(t)); got != 3 {
		t.Fatalf("want 3 rows after actor b, got %d", got)
	}
}

// U-264.2 — the cap is per code: the same identity refusing the same task
// with a different code inside the window still writes its row.
func TestMutationRejectedCapIsPerCode(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "cap", nil).Key  // backlog, version 1
	e.move(t, key, "ready", "", "a") // version 2
	one := 1

	// Stale version first...
	if _, err := e.core.MoveTask(e.ctx(), e.board, key, "in_progress", "", &one, "a"); err == nil {
		t.Fatal("stale move: want VERSION_CONFLICT")
	}
	// ...then an illegal transition (same actor, same instant, same task).
	// ready -> review requires a reviewer (the reviewer-required entry law).
	if _, err := e.core.MoveTask(e.ctx(), e.board, key, "review", "", nil, "a"); err == nil {
		t.Fatal("review entry without reviewer: want FORBIDDEN_TRANSITION")
	}
	evs := e.rejectedEvents(t)
	if len(evs) != 2 {
		t.Fatalf("want 2 rows (conflict + forbidden), got %d", len(evs))
	}
	if _, code := mustRejectData(t, evs[1]); code != model.CodeForbiddenTransition {
		t.Fatalf("second row code = %q, want FORBIDDEN_TRANSITION", code)
	}
}

// U-264.3 — NOT_READY: claiming a task that is not in the claimable status.
func TestMutationRejectedNotReady(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "notready", nil).Key // backlog: not claimable
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key, "b"); err == nil {
		t.Fatal("claim of a backlog task: want NOT_READY")
	}
	evs := e.rejectedEvents(t)
	if len(evs) != 1 {
		t.Fatalf("want 1 row, got %d", len(evs))
	}
	attempted, code := mustRejectData(t, evs[0])
	if attempted != "claim" || code != model.CodeNotReady {
		t.Fatalf("data = {attempted:%q code:%q}, want {claim NOT_READY}", attempted, code)
	}
}

// U-264.4 — a stale patch writes the row with the touched fields named.
func TestMutationRejectedPatch(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "patch", nil).Key
	ninety := 99
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Status: "ready"}, &ninety, "a"); err == nil {
		t.Fatal("stale patch: want VERSION_CONFLICT")
	}
	evs := e.rejectedEvents(t)
	if len(evs) != 1 {
		t.Fatalf("want 1 row, got %d", len(evs))
	}
	attempted, code := mustRejectData(t, evs[0])
	if attempted != "patch status" || code != model.CodeVersionConflict {
		t.Fatalf("data = {attempted:%q code:%q}, want {patch status VERSION_CONFLICT}", attempted, code)
	}
}

// U-264.5 — the other error classes write nothing: the log records the
// 409-class refusals, not every error.
func TestMutationRejectedOtherCodesWriteNothing(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "other", nil).Key
	self := "a"

	// Unknown target status: BAD_REQUEST.
	if _, err := e.core.MoveTask(e.ctx(), e.board, key, "nonsense", "", nil, self); err == nil {
		t.Fatal("unknown target: want BAD_REQUEST")
	}
	// Self-review: FORBIDDEN (a distinct code, outside the 409 trio).
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Reviewer: &self}, intPtr(1), self); err == nil {
		t.Fatal("self-review: want FORBIDDEN")
	}
	// Missing task: NOT_FOUND.
	if _, err := e.core.MoveTask(e.ctx(), e.board, key+"-missing", "ready", "", nil, self); err == nil {
		t.Fatal("missing task: want NOT_FOUND")
	}
	if evs := e.rejectedEvents(t); len(evs) != 0 {
		t.Fatalf("want 0 mutation-rejected rows for non-409 errors, got %d", len(evs))
	}
}

func intPtr(n int) *int { return &n }
