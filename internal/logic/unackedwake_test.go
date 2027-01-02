// SPDX-License-Identifier: AGPL-3.0-only

// unackedwake_test.go — the attention sweep's unacked-wake mark
// (LIA-1463): the sender-blind signal for a wake that LANDED but was
// never answered. The mark stands while the row's latest mention is to a
// registered agent (LIA-713), older than the unacked window, and the
// target has posted no ack comment since. A later ack comment from the
// target, a fresh (in-flight) mention, an unresolvable target, or a
// terminal row marks nothing — and a FAILED delivery belongs to the
// not-reached class (checked first), never to this one. The mark is
// absolute (the mention's instant), so it is byte-identical tick after
// tick — "marked exactly once".
package logic

import (
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// uwRegister makes "w" a registered agent live on the board (the
// GetAgent resolution the mark's LIA-713 law reads), so a mention aimed
// at w is a wake to a real target.
func uwRegister(t *testing.T, e *env) {
	t.Helper()
	if err := store.SetAgentRoles(e.ctx(), e.core.db, "w", []string{model.RoleReviewer}, e.clock.Now()); err != nil {
		t.Fatalf("register w: %v", err)
	}
	if err := store.TouchAgentBoard(e.ctx(), e.core.db, e.board, "w", e.clock.Now()); err != nil {
		t.Fatalf("touch w: %v", err)
	}
}

// uwRetouch keeps the target alive on the board at "now". The liveness
// clock (LivenessWindow) is independent of the mention's age: a test that
// advances past the unacked window must re-touch the target, or the
// liveness guard would read a live target as dead and mask the class
// under test.
func uwRetouch(t *testing.T, e *env) {
	t.Helper()
	if err := store.TouchAgentBoard(e.ctx(), e.core.db, e.board, "w", e.clock.Now()); err != nil {
		t.Fatalf("retouch w: %v", err)
	}
}

// uwSetup builds the mark's standing shape: a ready row (the ready role
// carries no stale class, so the unacked-wake class is the one in play),
// a registered target, and an agent-authored mention to it. The clock is
// then advanced past the unacked window so the silence is a signal, not
// an in-flight wake.
func uwSetup(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t, longTTLWorkflow())
	uwRegister(t, e)
	key := e.add(t, "answered me?", nil).Key
	e.move(t, key, "ready", "", "setup")
	id := nrTaskID(t, e, key)
	nrAppend(t, e, id, model.EventMentioned, "n", map[string]any{"at": "w"})
	// Past the 15m window: the mention is old enough that the silence is
	// a signal.
	e.clock.advance(16 * time.Minute)
	uwRetouch(t, e)
	return e, key
}

// TestUnackedWakeMarkSet — a delivered mention to a registered target,
// the window elapsed, no ack comment from the target: the sweep marks the
// row wake-unacked for the sender's queue.
func TestUnackedWakeMarkSet(t *testing.T) {
	e, key := uwSetup(t)
	if got := markOf(e.task(t, key)); nrMarked(got) {
		t.Fatalf("before the sweep: mark stands %q (the sweep is the only writer)", got)
	}
	e.sweep(t)
	got := markOf(e.task(t, key))
	if !strings.HasPrefix(got, "wake-unacked: @w since ") {
		t.Fatalf("mark = %q, want the wake-unacked class for w", got)
	}
}

// TestUnackedWakeMarkClearsOnAck — the target replies (an ack comment
// from w after the mention): the sender is no longer blind, and the mark
// clears the tick after the ack.
func TestUnackedWakeMarkClearsOnAck(t *testing.T) {
	e, key := uwSetup(t)
	e.sweep(t)
	if got := markOf(e.task(t, key)); !strings.HasPrefix(got, "wake-unacked") {
		t.Fatalf("setup: mark = %q, want the wake-unacked class", got)
	}
	// The ack: w posts a comment on the row after the mention.
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "on it", "", "w"); err != nil {
		t.Fatalf("ack comment: %v", err)
	}
	e.sweep(t)
	if got := markOf(e.task(t, key)); nrMarked(got) {
		t.Fatalf("mark after the target's ack = %q, want cleared", got)
	}
}

// TestUnackedWakeMarkFreshMention — a mention inside the window is in
// flight, not unanswered: no mark before the window elapses.
func TestUnackedWakeMarkFreshMention(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	uwRegister(t, e)
	key := e.add(t, "fresh wake", nil).Key
	e.move(t, key, "ready", "", "setup")
	id := nrTaskID(t, e, key)
	nrAppend(t, e, id, model.EventMentioned, "n", map[string]any{"at": "w"})
	// Inside the 15m window (advance only 5m): in flight, no mark.
	e.clock.advance(5 * time.Minute)
	e.sweep(t)
	if got := markOf(e.task(t, key)); nrMarked(got) {
		t.Fatalf("mark for a fresh mention = %q, want none (in flight)", got)
	}
}

// TestUnackedWakeMarkUnregisteredTarget — LIA-713 stands: a mention at a
// name that never resolved to an agent is unresolvable history, not a
// pending ack: no mark, even past the window.
func TestUnackedWakeMarkUnregisteredTarget(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.add(t, "ghost wake", nil).Key
	e.move(t, key, "ready", "", "setup")
	id := nrTaskID(t, e, key)
	nrAppend(t, e, id, model.EventMentioned, "n", map[string]any{"at": "ghost"})
	e.clock.advance(16 * time.Minute)
	e.sweep(t)
	if got := markOf(e.task(t, key)); nrMarked(got) {
		t.Fatalf("mark for an unregistered target = %q, want none (LIA-713)", got)
	}
}

// TestUnackedWakeMarkNotBeforeNotReached — the not-reached class owns a
// FAILED delivery, and the unacked-wake mark must never relabel it. The
// shape that matters: an AGENT-authored mention (the unacked-wake class's
// own — a board-authored one is rejected by the board-actor guard before
// any outcome is read, the false comfort the old hollow shape gave), its
// delivery outcome a not-reached, and later row activity that supersedes
// the not-reached MARK. With the mark superseded the sweep reaches the
// unacked-wake class; the delivery-outcome pairing must keep it from
// marking a failed wake as unanswered.
func TestUnackedWakeMarkNotBeforeNotReached(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	uwRegister(t, e)
	key := e.add(t, "failed then silent", nil).Key
	e.move(t, key, "ready", "", "setup")
	id := nrTaskID(t, e, key)
	// An AGENT-authored mention — the unacked-wake class's own shape.
	src := nrAppend(t, e, id, model.EventMentioned, "n", map[string]any{"at": "w"})
	// Its delivery FAILED: a not-reached outcome paired with the mention.
	nrAppend(t, e, id, model.EventNotReached, "n", map[string]any{"target": "w", "source": src})
	// Later row activity supersedes the not-reached MARK (its latest-event
	// condition) but is not an engagement event, so the delivery outcome
	// still pairs with the mention.
	nrAppend(t, e, id, model.EventCommented, "n", map[string]any{"comment_id": 1})
	e.clock.advance(16 * time.Minute)
	uwRetouch(t, e)
	e.sweep(t)
	got := markOf(e.task(t, key))
	if strings.HasPrefix(got, "wake-unacked") {
		t.Fatalf("mark = %q, want no wake-unacked (a failed delivery is the not-reached class's story, never an unanswered one)", got)
	}
}

// TestUnackedWakeMarkBoardActor — a board-authored wake is owned by the
// board's own classes (the reviewer ping, the dead-reviewer wake, the
// scheduled wake); the unacked-wake mark is the AGENT sender's blind spot
// and never marks a board wake.
func TestUnackedWakeMarkBoardActor(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	uwRegister(t, e)
	key := e.add(t, "board wake", nil).Key
	e.move(t, key, "ready", "", "setup")
	id := nrTaskID(t, e, key)
	nrAppend(t, e, id, model.EventMentioned, boardActor, map[string]any{"at": "w"})
	e.clock.advance(16 * time.Minute)
	uwRetouch(t, e)
	e.sweep(t)
	if got := markOf(e.task(t, key)); nrMarked(got) {
		t.Fatalf("mark for a board-authored wake = %q, want none (the board's classes own it)", got)
	}
}

// TestUnackedWakeMarkReviewerTarget — a wake aimed at the row's OWN
// current reviewer is a review wake (the review classes own it); the
// unacked-wake mark must not duplicate or outlive them.
func TestUnackedWakeMarkReviewerTarget(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	uwRegister(t, e)
	key := e.add(t, "reviewer wake", nil).Key
	e.move(t, key, "ready", "", "setup")
	setReviewer(t, e, key, "a1") // the row's reviewer becomes dave
	// Keep the reviewer alive on the board so the reviewer-dead class does
	// not fire ahead of this one (the named cause must be this guard).
	if err := store.TouchAgentBoard(e.ctx(), e.core.db, e.board, "dave", e.clock.Now()); err != nil {
		t.Fatalf("touch dave: %v", err)
	}
	id := nrTaskID(t, e, key)
	// A wake aimed at the row's OWN reviewer — a review wake.
	nrAppend(t, e, id, model.EventMentioned, "n", map[string]any{"at": "dave"})
	e.clock.advance(16 * time.Minute)
	uwRetouch(t, e)
	e.sweep(t)
	if got := markOf(e.task(t, key)); nrMarked(got) {
		t.Fatalf("mark for a reviewer-target wake = %q, want none (the review classes own it)", got)
	}
}

// TestUnackedWakeMarkTerminalRow — the sweep never marks a terminal row:
// a mention on a row that has reached an end status marks nothing, even
// past the window with no ack.
func TestUnackedWakeMarkTerminalRow(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	uwRegister(t, e)
	key := e.add(t, "terminal wake", nil).Key
	e.move(t, key, "ready", "", "setup")
	id := nrTaskID(t, e, key)
	nrAppend(t, e, id, model.EventMentioned, "n", map[string]any{"at": "w"})
	e.clock.advance(16 * time.Minute)
	uwRetouch(t, e)
	// The row reaches an end status: the terminal law clears the class.
	e.done(t, key, "terminal-row test: the row has reached its end status", "setup")
	e.sweep(t)
	if got := markOf(e.task(t, key)); nrMarked(got) {
		t.Fatalf("mark for a terminal row = %q, want none (the terminal law)", got)
	}
}

// TestUnackedWakeMarkClearsOnRead — the target's named read clears the
// mark: a read that saw the mention's comment is the acknowledgment (the
// thread-read law) — a read is a look, not a reply, and the sender is no
// longer blind once the target has seen the wake. A target who reads the
// wake and never comments must not stay marked forever.
func TestUnackedWakeMarkClearsOnRead(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	uwRegister(t, e)
	key := e.add(t, "read but silent", nil).Key
	e.move(t, key, "ready", "", "setup")
	id := nrTaskID(t, e, key)
	// The mention carries the comment id of the comment that carried it.
	const mentionComment int64 = 42
	nrAppend(t, e, id, model.EventMentioned, "n", map[string]any{"at": "w", "comment_id": mentionComment})
	e.clock.advance(16 * time.Minute)
	uwRetouch(t, e)
	// The target reads the thread up to the mention's comment: the named
	// read is the acknowledgment — no comment needed.
	if err := store.UpsertThreadRead(e.ctx(), e.core.db, id, "w", mentionComment, e.clock.Now()); err != nil {
		t.Fatalf("thread read: %v", err)
	}
	e.sweep(t)
	if got := markOf(e.task(t, key)); nrMarked(got) {
		t.Fatalf("mark after the target's named read = %q, want cleared (a read is the acknowledgment)", got)
	}
}

// TestUnackedWakeMarkDeadTarget — a dead target is never nagged:
// liveness is per-board, and a registered-but-dead agent never acks. The
// dead-reviewer reflex / the not-reached class own the dead case; this
// mark is for a wake to a target ALIVE on this board.
func TestUnackedWakeMarkDeadTarget(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	uwRegister(t, e)
	key := e.add(t, "dead target", nil).Key
	e.move(t, key, "ready", "", "setup")
	id := nrTaskID(t, e, key)
	nrAppend(t, e, id, model.EventMentioned, "n", map[string]any{"at": "w"})
	e.clock.advance(16 * time.Minute)
	// NO re-touch: uwRegister touched w at t=0, and the 16m advance put
	// the touch past the 5m LivenessWindow, so boardLiveness reads w as
	// dead — a registered agent that is dead on this board is never nagged.
	e.sweep(t)
	if got := markOf(e.task(t, key)); nrMarked(got) {
		t.Fatalf("mark for a dead target = %q, want none (the dead-reviewer reflex owns it)", got)
	}
}
