// SPDX-License-Identifier: AGPL-3.0-only

// handover_test.go — the handover operation (docs/engine-features.md §6,
// LIA-38): the effect, the law refusals (the standing U6 class), and the
// no re-claim race. Fake clock, store-level, like the rest of the suite.
package logic

import (
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// register names an agent on the roster (the roster law: the successor
// must be a named agent). Store-level, like the rest of the suite.
func (e *env) register(t *testing.T, name string) {
	t.Helper()
	if err := store.UpsertAgent(e.ctx(), e.core.db, name, "", 0, e.clock.now); err != nil {
		t.Fatalf("register %s: %v", name, err)
	}
}

// handover wraps Core.Handover for tests (an empty branch string means
// "no branch"; the abandon variant passes "").
func (e *env) handover(t *testing.T, key, to, note, branch, actor string) (*model.Task, error) {
	t.Helper()
	var bp *string
	if branch != "" {
		bp = &branch
	}
	return e.core.Handover(e.ctx(), e.board, key, to, note, bp, actor)
}

// unchanged asserts the refusal left the row as it was (version,
// assignee, status).
func (e *env) unchanged(t *testing.T, key string, before *model.Task) {
	t.Helper()
	after := e.task(t, key)
	if after.Version != before.Version || after.Assignee != before.Assignee || after.Status != before.Status {
		t.Fatalf("row changed: version %d→%d, assignee %q→%q, status %q→%q",
			before.Version, after.Version, before.Assignee, after.Assignee, before.Status, after.Status)
	}
}

// The effect: handover on an active-role task transfers the assignee and
// starts a fresh claim TTL for the successor; status and reviewer
// unchanged; version bumped; exactly one task-handover event with the
// stamped fields.
func TestHandoverEffect(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	e.register(t, "opencode") // the successor: a named agent
	a := e.add(t, "wip", func(s *model.TaskSpec) { s.Reviewer = "rev" }).Key
	e.move(t, a, "ready", "", "s")
	if r := e.claim(t, "hermes"); r.Held || r.Task == nil || r.Task.Key != a {
		t.Fatalf("claim: %+v", r)
	}
	before := e.task(t, a)

	const note = "WIP on handover/T-1/hermes at deadbeef"
	e.clock.advance(5 * time.Minute)
	out, err := e.handover(t, a, "opencode", note, "handover/T-1/hermes", "greg")
	if err != nil {
		t.Fatalf("handover: %v", err)
	}
	// Successor's claim starts at the handover (fresh TTL).
	if out.Assignee != "opencode" || out.ClaimExpiresAt == nil {
		t.Fatalf("successor claim: assignee=%q ttl=%v", out.Assignee, out.ClaimExpiresAt)
	}
	if want := e.clock.now.Add(30 * time.Minute); !out.ClaimExpiresAt.Equal(want) {
		t.Fatalf("fresh TTL = %v, want %v", *out.ClaimExpiresAt, want)
	}
	// Status and reviewer unchanged.
	if out.Status != before.Status || out.Reviewer != before.Reviewer {
		t.Fatalf("status/reviewer changed: %s/%s → %s/%s",
			before.Status, before.Reviewer, out.Status, out.Reviewer)
	}
	// Version bumped exactly once.
	if out.Version != before.Version+1 {
		t.Fatalf("version = %d, want %d", out.Version, before.Version+1)
	}
	// Exactly one task-handover event, with the stamped fields.
	evs := e.events(t, 0)
	var ho *model.Event
	n := 0
	for i := range evs {
		if evs[i].Kind != model.EventTaskHandover {
			continue
		}
		n++
		ho = &evs[i]
	}
	if n != 1 || ho == nil {
		t.Fatalf("task-handover events = %d, want 1", n)
	}
	if ho.Actor != "greg" || ho.Task == nil || *ho.Task != a {
		t.Fatalf("event stamp: actor=%q task=%v", ho.Actor, ho.Task)
	}
	data, _ := ho.Data.(map[string]any)
	if data["from"] != "hermes" || data["to"] != "opencode" ||
		data["note"] != note || data["branch"] != "handover/T-1/hermes" {
		t.Fatalf("event data: %+v", data)
	}

	// The outgoing claim is gone at the handover instant: hermes holds
	// nothing, and the successor's heartbeat returns the task (TTL
	// refreshed).
	if r := e.claim(t, "hermes"); r.Held || r.Task != nil {
		t.Fatalf("outgoing agent still holds work: %+v", r)
	}
	e.clock.advance(time.Minute)
	r2 := e.claim(t, "opencode")
	if !r2.Held || r2.Task == nil || r2.Task.Key != a {
		t.Fatalf("successor heartbeat: %+v", r2)
	}
	if r2.Task.ClaimExpiresAt == nil || !r2.Task.ClaimExpiresAt.After(*out.ClaimExpiresAt) {
		t.Fatalf("heartbeat did not refresh the successor's TTL: %v vs %v",
			r2.Task.ClaimExpiresAt, out.ClaimExpiresAt)
	}
	// Reaper no-op before the successor's TTL: a write 24 minutes after
	// the handover (29 < 30) does not touch the row, and the outgoing
	// agent's idle claim is a plain no-op on it.
	e.clock.advance(24 * time.Minute)
	if r3 := e.claim(t, "hermes"); r3.Held || r3.Task != nil {
		t.Fatalf("hermes claimed something: %+v", r3)
	}
	after := e.task(t, a)
	if after.Assignee != "opencode" || after.Version != r2.Task.Version {
		t.Fatalf("reaper touched the row: assignee=%q version=%d (want %d)",
			after.Assignee, after.Version, r2.Task.Version)
	}
}

// The blocked-role extension (M9 D1, LIA-47): the M8 incident replayed —
// the task a down agent left BLOCKED is taken over through the same op:
// assignee := to, a fresh claim TTL, status and reviewer unchanged (still
// blocked, with its stored context intact), exactly one task-handover
// event, and the successor can proceed (unblocking re-arms the claim for
// them).
func TestHandoverBlockedEffect(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	e.register(t, "opencode") // the successor: a named agent
	a := e.add(t, "wip", func(s *model.TaskSpec) { s.Reviewer = "rev" }).Key
	e.move(t, a, "ready", "", "s")
	if r := e.claim(t, "hermes"); r.Held || r.Task == nil || r.Task.Key != a {
		t.Fatalf("claim: %+v", r)
	}
	// hermes blocks (the row keeps its assignee and stored status), then
	// goes down: no heartbeat, nothing else that can touch the row.
	if out := e.move(t, a, "blocked", "waiting on a host-side action", "hermes"); out.Status != "blocked" {
		t.Fatalf("block: %+v", out)
	}
	before := e.task(t, a)

	const note = "hermes down since 01:34Z; WIP pushed; resume from the branch"
	e.clock.advance(5 * time.Minute)
	out, err := e.handover(t, a, "opencode", note, "", "greg")
	if err != nil {
		t.Fatalf("blocked handover: %v", err)
	}
	// The takeover: assignee := to, fresh TTL for the successor.
	if out.Assignee != "opencode" || out.ClaimExpiresAt == nil {
		t.Fatalf("successor claim: assignee=%q ttl=%v", out.Assignee, out.ClaimExpiresAt)
	}
	if want := e.clock.now.Add(30 * time.Minute); !out.ClaimExpiresAt.Equal(want) {
		t.Fatalf("fresh TTL = %v, want %v", *out.ClaimExpiresAt, want)
	}
	// Status and reviewer unchanged (still blocked).
	if out.Status != before.Status || out.Reviewer != before.Reviewer {
		t.Fatalf("status/reviewer changed: %s/%s → %s/%s",
			before.Status, before.Reviewer, out.Status, out.Reviewer)
	}
	if out.Version != before.Version+1 {
		t.Fatalf("version = %d, want %d", out.Version, before.Version+1)
	}
	// Exactly one task-handover event, with the stamped fields (no branch
	// key: the abandon-style handover of a down agent).
	evs := e.events(t, 0)
	var ho *model.Event
	n := 0
	for i := range evs {
		if evs[i].Kind != model.EventTaskHandover {
			continue
		}
		n++
		ho = &evs[i]
	}
	if n != 1 || ho == nil {
		t.Fatalf("task-handover events = %d, want 1", n)
	}
	data, _ := ho.Data.(map[string]any)
	if data["from"] != "hermes" || data["to"] != "opencode" || data["note"] != note {
		t.Fatalf("event data: %+v", data)
	}
	if _, ok := data["branch"]; ok {
		t.Fatalf("handover must not carry a branch key: %+v", data)
	}
	// The outgoing agent is gone from the row (its claim is over); the
	// successor can now drive it: unblock returns to the stored status
	// with the claim re-armed for the successor.
	if r := e.claim(t, "hermes"); r.Held || r.Task != nil {
		t.Fatalf("outgoing agent still holds work: %+v", r)
	}
	done := e.move(t, a, "in_progress", "", "opencode")
	if done.Status != "in_progress" || done.Assignee != "opencode" || done.ClaimExpiresAt == nil {
		t.Fatalf("unblock after takeover: status=%s assignee=%q ttl=%v",
			done.Status, done.Assignee, done.ClaimExpiresAt)
	}
}

// A blocked task with no assignee (blocked from ready, never claimed) is
// handover-able too: the op gives it an owner (the event's from is empty —
// there was no holder to hand from).
func TestHandoverBlockedUnassigned(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.register(t, "opencode")
	a := e.add(t, "unclaimed", nil).Key
	e.move(t, a, "ready", "", "s")
	if out := e.move(t, a, "blocked", "waiting on the network", "s"); out.Assignee != "" {
		t.Fatalf("precondition: blocked-from-ready task has assignee %q", out.Assignee)
	}
	out, err := e.handover(t, a, "opencode", "take ownership of the blocked row", "", "greg")
	if err != nil {
		t.Fatalf("handover: %v", err)
	}
	if out.Assignee != "opencode" || out.Status != "blocked" {
		t.Fatalf("takeover: assignee=%q status=%q", out.Assignee, out.Status)
	}
	evs := e.events(t, 0)
	var ho *model.Event
	for i := range evs {
		if evs[i].Kind == model.EventTaskHandover {
			ho = &evs[i]
		}
	}
	if ho == nil {
		t.Fatalf("no task-handover event")
	}
	if data, _ := ho.Data.(map[string]any); data["from"] != "" || data["to"] != "opencode" {
		t.Fatalf("event data: %+v", data)
	}
}

// The abandon variant: the same operation with an empty branch — the
// event carries no branch key (the note is the boundary between the lost
// work and the new work).
func TestHandoverAbandonVariant(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.register(t, "opencode") // the successor: a named agent
	a := e.add(t, "lost", nil).Key
	e.move(t, a, "ready", "", "s")
	e.claim(t, "hermes")

	out, err := e.handover(t, a, "opencode", "hermes down since 01:34Z; WIP presumed lost", "", "greg")
	if err != nil {
		t.Fatalf("handover: %v", err)
	}
	if out.Assignee != "opencode" {
		t.Fatalf("assignee = %q, want opencode", out.Assignee)
	}
	evs := e.events(t, 0)
	var ho *model.Event
	for i := range evs {
		if evs[i].Kind == model.EventTaskHandover {
			ho = &evs[i]
		}
	}
	if ho == nil {
		t.Fatalf("no task-handover event")
	}
	data, _ := ho.Data.(map[string]any)
	if _, ok := data["branch"]; ok {
		t.Fatalf("abandon variant must not carry a branch key: %+v", data)
	}
	if data["note"] != "hermes down since 01:34Z; WIP presumed lost" {
		t.Fatalf("note: %+v", data)
	}
}

// Law refusals (the standing U6 class): each refusal leaves the row
// unchanged (version, assignee, status).
func TestHandoverLawRefusals(t *testing.T) {
	t.Run("non_active_role_ready", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		a := e.add(t, "ready", nil).Key
		e.move(t, a, "ready", "", "s")
		before := e.task(t, a)
		_, err := e.handover(t, a, "bob", "note", "", "greg")
		if code := e.code(t, err); code != model.CodeForbiddenTransition {
			t.Fatalf("code = %s, want FORBIDDEN_TRANSITION", code)
		}
		e.unchanged(t, a, before)
	})

	t.Run("non_active_role_terminal", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		a := e.add(t, "terminal", nil).Key
		e.move(t, a, "ready", "", "s")
		e.claim(t, "hermes")
		e.done(t, a, "evidence", "hermes")
		before := e.task(t, a)
		_, err := e.handover(t, a, "bob", "note", "", "greg")
		if code := e.code(t, err); code != model.CodeForbiddenTransition {
			t.Fatalf("code = %s, want FORBIDDEN_TRANSITION", code)
		}
		e.unchanged(t, a, before)
	})

	t.Run("self_handover", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		a := e.add(t, "self", nil).Key
		e.move(t, a, "ready", "", "s")
		e.claim(t, "hermes")
		before := e.task(t, a)
		_, err := e.handover(t, a, "bob", "note", "", "hermes")
		if code := e.code(t, err); code != model.CodeForbidden {
			t.Fatalf("code = %s, want FORBIDDEN", code)
		}
		e.unchanged(t, a, before)
	})

	t.Run("empty_note", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		a := e.add(t, "note", nil).Key
		e.move(t, a, "ready", "", "s")
		e.claim(t, "hermes")
		before := e.task(t, a)
		_, err := e.handover(t, a, "bob", "", "", "greg")
		if code := e.code(t, err); code != model.CodeNoteRequired {
			t.Fatalf("code = %s, want NOTE_REQUIRED", code)
		}
		e.unchanged(t, a, before)
	})

	t.Run("unknown_successor", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		a := e.add(t, "ghost", nil).Key
		e.move(t, a, "ready", "", "s")
		e.claim(t, "hermes")
		before := e.task(t, a)
		_, err := e.handover(t, a, "ghost", "note", "", "greg")
		if code := e.code(t, err); code != model.CodeNotFound {
			t.Fatalf("code = %s, want NOT_FOUND", code)
		}
		e.unchanged(t, a, before)
	})

	t.Run("review_role_refused", func(t *testing.T) {
		// The reviewer's approve/reject is the path out of review, not a
		// handover.
		e := newEnv(t, model.W2ReviewGated)
		a := e.add(t, "inreview", func(s *model.TaskSpec) { s.Reviewer = "greg" }).Key
		e.move(t, a, "ready", "", "s")
		e.claim(t, "hermes")
		e.move(t, a, "review", "", "hermes")
		before := e.task(t, a)
		if before.Status != "review" {
			t.Fatalf("precondition: status = %s, want review", before.Status)
		}
		_, err := e.handover(t, a, "bob", "note", "", "greg")
		if code := e.code(t, err); code != model.CodeForbiddenTransition {
			t.Fatalf("code = %s, want FORBIDDEN_TRANSITION", code)
		}
		e.unchanged(t, a, before)
	})

	// The law holds uniformly on blocked rows (M9 D1): the new role
	// gains no new loopholes.
	t.Run("blocked_self_handover", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		e.register(t, "bob")
		a := e.add(t, "selfblk", nil).Key
		e.move(t, a, "ready", "", "s")
		e.claim(t, "hermes")
		e.move(t, a, "blocked", "waiting", "hermes")
		before := e.task(t, a)
		_, err := e.handover(t, a, "bob", "note", "", "hermes")
		if code := e.code(t, err); code != model.CodeForbidden {
			t.Fatalf("code = %s, want FORBIDDEN (self-handover is refused on blocked rows too)", code)
		}
		e.unchanged(t, a, before)
	})

	t.Run("blocked_empty_note", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		e.register(t, "bob")
		a := e.add(t, "blknote", nil).Key
		e.move(t, a, "ready", "", "s")
		e.claim(t, "hermes")
		e.move(t, a, "blocked", "waiting", "hermes")
		before := e.task(t, a)
		_, err := e.handover(t, a, "bob", "", "", "greg")
		if code := e.code(t, err); code != model.CodeNoteRequired {
			t.Fatalf("code = %s, want NOTE_REQUIRED", code)
		}
		e.unchanged(t, a, before)
	})

	t.Run("blocked_unknown_successor", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		a := e.add(t, "blkghost", nil).Key
		e.move(t, a, "ready", "", "s")
		e.claim(t, "hermes")
		e.move(t, a, "blocked", "waiting", "hermes")
		before := e.task(t, a)
		_, err := e.handover(t, a, "ghost", "note", "", "greg")
		if code := e.code(t, err); code != model.CodeNotFound {
			t.Fatalf("code = %s, want NOT_FOUND", code)
		}
		e.unchanged(t, a, before)
	})

	t.Run("no_such_task", func(t *testing.T) {
		e := newEnv(t, model.W1Default)
		_, err := e.handover(t, "T-999", "bob", "note", "", "greg")
		if code := e.code(t, err); code != model.CodeNotFound {
			t.Fatalf("code = %s, want NOT_FOUND", code)
		}
	})
}
