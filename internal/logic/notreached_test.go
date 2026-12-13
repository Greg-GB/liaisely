// SPDX-License-Identifier: AGPL-3.0-only

// notreached_test.go — the attention sweep's not-reached mark
// (docs/dispatcher-engagement.md §2/§4, LIA-755): the owner-queue signal
// for a wake that never landed. The mark stands only while the
// not-reached record is (a) the row's latest delivery outcome, (b) the
// row's latest event (the sweep's own mark events excluded), (c) aimed
// at a registered agent (LIA-713: an unresolvable name is history, not
// a dead watcher), and (d) not a user @-mention (a mention-sourced
// record whose source actor is not the board is the retired class;
// only a board-authored wake marks). The mark is absolute (the
// record's instant), so it is byte-identical tick after tick —
// "marked exactly once".
package logic

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// nrMarked reports whether the mark stands: markOf renders an absent
// reason as its "<nil>" sentinel.
func nrMarked(s string) bool {
	return s != "" && s != "<nil>"
}

// nrTaskID is the row's store id (the raw-append fixtures need it).
func nrTaskID(t *testing.T, e *env, key string) int64 {
	t.Helper()
	tr, err := store.GetTaskByBoardKey(e.ctx(), e.core.db, e.board, key)
	if err != nil || tr == nil {
		t.Fatalf("task row %s: %v", key, err)
	}
	return tr.ID
}

// nrAppend writes one raw event row (bypassing the publish seam — the
// mark's law is a reading law: these fixtures construct the state the
// sweep reads, and the seam's write path is pinned by the property
// walk and the e2e).
func nrAppend(t *testing.T, e *env, taskID int64, kind model.EventKind, actor string, data map[string]any) int64 {
	t.Helper()
	var seq int64
	err := store.WriteTx(e.ctx(), e.core.db, func(tx *sql.Tx) error {
		var err error
		seq, err = store.AppendEvent(e.ctx(), tx, e.board, &taskID, string(kind), actor, dataJSON(data), e.clock.Now())
		return err
	})
	if err != nil {
		t.Fatalf("append %s: %v", kind, err)
	}
	return seq
}

// nrSetup builds the mark's standing shape through the real seam: the
// row is held by "n", its reviewer is "w" — a registered agent with no
// held channel — and "n" moves the row into review, so the delivery
// outcome is a not-reached for w (source: the move, a board-shaped
// trigger, not a user mention). The not-reached is the row's latest
// engagement AND its latest event.
func nrSetup(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t, model.W1Default)
	// "w": a registered watcher carrying the reviewer role (the
	// patch-time reviewer law), live on the board (a board touch —
	// the liveness the dead-reviewer reflex reads, so only the
	// not-reached mark is in play), with no held channel:
	// registered and alive, but no held long-poll.
	if err := store.SetAgentRoles(e.ctx(), e.core.db, "w", []string{model.RoleReviewer}, e.clock.Now()); err != nil {
		t.Fatalf("register w: %v", err)
	}
	if err := store.TouchAgentBoard(e.ctx(), e.core.db, e.board, "w", e.clock.Now()); err != nil {
		t.Fatalf("touch w: %v", err)
	}
	key := e.add(t, "wake me", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "n") // "n" holds the row
	e.core.UnregisterChannel(e.board, "w")
	r := "w"
	v := e.task(t, key).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Reviewer: &r}, &v, "n"); err != nil {
		t.Fatalf("patch reviewer: %v", err)
	}
	if _, err := e.core.MoveTask(e.ctx(), e.board, key, "review", "", nil, "n"); err != nil {
		t.Fatalf("move to review: %v", err)
	}
	return e, key
}

// TestNotReachedMarkSet — the wake the board routed for this row never
// landed on a held channel, nothing has since moved the row, and the
// target is a registered agent: the sweep marks the row for the
// owner's queue.
func TestNotReachedMarkSet(t *testing.T) {
	e, key := nrSetup(t)
	if got := markOf(e.task(t, key)); nrMarked(got) {
		t.Fatalf("before the sweep: mark stands %q (the sweep is the only writer)", got)
	}
	e.sweep(t)
	got := markOf(e.task(t, key))
	if !strings.HasPrefix(got, "not-reached: wake to w undelivered since ") {
		t.Fatalf("mark = %q, want the not-reached class for w", got)
	}
}

// TestNotReachedMarkClearsOnRowActivity — any later row event
// supersedes the record: the row is no longer stuck on an undelivered
// wake, and the mark clears the tick after the activity.
func TestNotReachedMarkClearsOnRowActivity(t *testing.T) {
	e, key := nrSetup(t)
	e.sweep(t)
	if got := markOf(e.task(t, key)); !strings.HasPrefix(got, "not-reached") {
		t.Fatalf("setup: mark = %q, want the not-reached class", got)
	}
	// A plain comment (no @): a row event after the record.
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "moved on", "", "n"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	e.sweep(t)
	if got := markOf(e.task(t, key)); nrMarked(got) {
		t.Fatalf("mark after row activity = %q, want cleared", got)
	}
}

// TestNotReachedMarkSupersededByDelivered — the watcher reconnects (its
// channel is back) and the next wake lands: the row's latest delivery
// outcome is a delivered ack, and the mark clears.
func TestNotReachedMarkSupersededByDelivered(t *testing.T) {
	e, key := nrSetup(t)
	e.sweep(t)
	if got := markOf(e.task(t, key)); !strings.HasPrefix(got, "not-reached") {
		t.Fatalf("setup: mark = %q, want the not-reached class", got)
	}
	// The reconnection: w's channel is back, and the next mention lands.
	e.core.RegisterChannel(e.board, "w")
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "re: back online", "w", "n"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	e.sweep(t)
	if got := markOf(e.task(t, key)); nrMarked(got) {
		t.Fatalf("mark after the delivered ack = %q, want cleared", got)
	}
}

// TestNotReachedMarkClearsOnEndRole — a row that ends leaves the active
// role: the mark is a signal about a live wake, and the end clears it
// by role (no record needed — the row is no longer a place a wake
// stalls). The cancel end is the exit a non-reviewer can take from
// review (the primary end is the reviewer's approve, or the
// superseded record).
func TestNotReachedMarkClearsOnEndRole(t *testing.T) {
	e, key := nrSetup(t)
	e.sweep(t)
	if got := markOf(e.task(t, key)); !strings.HasPrefix(got, "not-reached") {
		t.Fatalf("setup: mark = %q, want the not-reached class", got)
	}
	// The holder cancels the row from review (a self-wake: the terminal
	// move names the holder, so no delivery record — the end clears the
	// mark by role).
	if _, err := e.core.MoveTask(e.ctx(), e.board, key, "cancelled", "wrapped", nil, "n"); err != nil {
		t.Fatalf("move to cancelled: %v", err)
	}
	e.sweep(t)
	if got := markOf(e.task(t, key)); nrMarked(got) {
		t.Fatalf("mark on an ended row = %q, want cleared by role", got)
	}
}

// TestNotReachedMarkUnregisteredTarget — LIA-713 stands: a name that
// never resolved to an agent (a decorative @, a typo, a departed name)
// is unresolvable history, not a dead watcher: no mark, even when the
// not-reached is the row's latest engagement and latest event.
func TestNotReachedMarkUnregisteredTarget(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "t", nil).Key
	id := nrTaskID(t, e, key)
	// A board-authored ping at a name that was never registered, and
	// the not-reached it would have written.
	src := nrAppend(t, e, id, model.EventMentioned, boardActor, map[string]any{"at": "ghost"})
	nrAppend(t, e, id, model.EventNotReached, boardActor, map[string]any{"target": "ghost", "source": src})
	e.sweep(t)
	if got := markOf(e.task(t, key)); nrMarked(got) {
		t.Fatalf("mark for an unregistered target = %q, want none (LIA-713)", got)
	}
}

// TestNotReachedMarkMentionSourceGuard — the guard's boundary: the same
// record shape marks or not purely on the source event's actor. A
// user @-mention (source actor not the board) is the retired class —
// never a board wake, never a mark; the board-authored ping (the R1
// wake) is a wake the board owns, and it marks.
func TestNotReachedMarkMentionSourceGuard(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "t", nil).Key
	id := nrTaskID(t, e, key)
	if err := store.SetAgentRoles(e.ctx(), e.core.db, "w", []string{model.RoleReviewer}, e.clock.Now()); err != nil {
		t.Fatalf("register w: %v", err)
	}
	if err := store.TouchAgentBoard(e.ctx(), e.core.db, e.board, "w", e.clock.Now()); err != nil {
		t.Fatalf("touch w: %v", err)
	}

	// (a) The user @-mention: a registered target, the row's latest
	// engagement, the row's latest event — and still no mark.
	src := nrAppend(t, e, id, model.EventMentioned, "n", map[string]any{"at": "w"})
	nrAppend(t, e, id, model.EventNotReached, boardActor, map[string]any{"target": "w", "source": src})
	e.sweep(t)
	if got := markOf(e.task(t, key)); nrMarked(got) {
		t.Fatalf("user-mention not-reached marked: %q, want none (the retired class)", got)
	}

	// (b) The twin: the board-authored ping, same shape — it marks.
	src = nrAppend(t, e, id, model.EventMentioned, boardActor, map[string]any{"at": "w"})
	nrAppend(t, e, id, model.EventNotReached, boardActor, map[string]any{"target": "w", "source": src})
	e.sweep(t)
	if got := markOf(e.task(t, key)); !strings.HasPrefix(got, "not-reached: wake to w undelivered since ") {
		t.Fatalf("board-ping not-reached: mark = %q, want the not-reached class", got)
	}
}
