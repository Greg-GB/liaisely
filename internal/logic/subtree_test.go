// SPDX-License-Identifier: AGPL-3.0-only

// subtree_test.go — the subtree bulk move (LIA-251): post-order per-row
// moves through the normal MoveTask path, the refusal-as-data envelope,
// the rollup law left intact, and the per-row audit events.
package logic

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// placeIn moves a fixture row to a status without tripping the claim cap:
// in_progress is claimed by the named actor (one held row per actor —
// max_held=1), done/cancelled go through plain moves.
func placeIn(t *testing.T, e *env, key, status, actor string) {
	t.Helper()
	switch status {
	case "backlog":
	case "ready":
		e.move(t, key, "ready", "", "a")
	case "in_progress":
		e.move(t, key, "ready", "", "a")
		e.move(t, key, "in_progress", "", actor)
	case "done":
		e.move(t, key, "done", "evidence", "a")
	case "cancelled":
		e.move(t, key, "cancelled", "", "a")
	default:
		t.Fatalf("fixture: unknown status %q", status)
	}
}

// TestSubtreeMoveAllSucceeds — a legal tree moved to cancelled by the
// tree's owner: every row moves, children before parent, the report is
// all-OK, and each row left exactly one ordinary task-moved event (no
// batch event kind). The owner (max_held=1) holds the root; the leaves
// sit in unassigned statuses. The tree is flat on purpose: a deeper tree
// always contains a non-active parent, and the rollup law ends that
// parent itself when its last child goes terminal (pinned in
// TestSubtreeMoveRollupIntact) — an all-success run is the flat shape.
func TestSubtreeMoveAllSucceeds(t *testing.T) {
	e := newEnv(t, model.W1Default)
	root := e.add(t, "root", nil).Key
	c1 := e.add(t, "c1", func(s *model.TaskSpec) { s.Parent = root }).Key
	c2 := e.add(t, "c2", func(s *model.TaskSpec) { s.Parent = root }).Key
	c3 := e.add(t, "c3", func(s *model.TaskSpec) { s.Parent = root }).Key
	placeIn(t, e, root, "in_progress", "a")
	placeIn(t, e, c1, "ready", "a")
	placeIn(t, e, c2, "backlog", "a")
	placeIn(t, e, c3, "ready", "a")
	before := e.lastSeq(t)

	rep, err := e.core.SubtreeMove(e.ctx(), e.board, root, "cancelled", "", "a")
	if err != nil {
		t.Fatalf("subtree move: %v", err)
	}
	if rep.Succeeded != 4 || rep.Refused != 0 {
		t.Fatalf("counts: succeeded=%d refused=%d, want 4/0: %+v", rep.Succeeded, rep.Refused, rep.Rows)
	}
	// Children in id order, then the root.
	wantOrder := []string{c1, c2, c3, root}
	for i, k := range wantOrder {
		if rep.Rows[i].Key != k || !rep.Rows[i].OK {
			t.Fatalf("row %d = %+v, want key %s ok", i, rep.Rows[i], k)
		}
	}
	// From-statuses: what each row sat in when its turn came.
	from := map[string]string{}
	for _, r := range rep.Rows {
		from[r.Key] = r.From
	}
	if from[c1] != "ready" || from[c2] != "backlog" || from[c3] != "ready" || from[root] != "in_progress" {
		t.Fatalf("from-statuses: %v", from)
	}
	// Audit: exactly one task-moved event per moved row (no batch event
	// kind); the active root's last child leaves one rollup-ready (the
	// reflex's own event, reason parent-active — it does not move). The
	// unassigned children's terminal moves also leave their engagement
	// records (the fallback-fired pick and its delivery outcome — Ch 2
	// and Ch 1+3); those are per-row records, not batch events.
	evs := e.events(t, before)
	var moved, rollupReady, fallbackFired, delivered, notReached int
	for _, ev := range evs {
		switch ev.Kind {
		case model.EventTaskMoved:
			moved++
		case model.EventRollupReady:
			rollupReady++
		case model.EventFallbackFired:
			fallbackFired++
		case model.EventDelivered:
			delivered++
		case model.EventNotReached:
			notReached++
		default:
			t.Fatalf("unexpected event kind %q (no batch events)", ev.Kind)
		}
	}
	if moved != 4 {
		t.Fatalf("task-moved events: got %d, want 4", moved)
	}
	if rollupReady != 1 {
		t.Fatalf("rollup-ready events: got %d, want 1 (root is active — the reflex may not end it)", rollupReady)
	}
	// The three unassigned children (ready/backlog → cancelled) fire the
	// fallback rung (Ch 2: a terminal fact on an unassigned row names no
	// holder); the claimed root (holder "a") does not.
	if fallbackFired != 3 {
		t.Fatalf("fallback-fired events: got %d, want 3 (the unassigned children)", fallbackFired)
	}
	// Each fallback pick holds a channel (the fixture's roster is
	// connected), so every pick lands as a delivered ack; none is
	// not-reached (Ch 1+3, LIA-755).
	if delivered != 3 || notReached != 0 {
		t.Fatalf("delivery outcomes: delivered %d (want 3), not-reached %d (want 0)", delivered, notReached)
	}
	// End state: every row cancelled.
	for _, k := range []string{root, c1, c2, c3} {
		if st := e.task(t, k).Status; st != "cancelled" {
			t.Fatalf("%s status = %s, want cancelled", k, st)
		}
	}
}

// TestSubtreeMoveRefusals — mixed legality on a 3-level tree: a terminal
// child (terminal is final), a foreignly-claimed child (assignee
// invariant), and the root itself (the container gate — c2 stays open,
// so the root cannot reach an end role) are refused with their codes
// while the legal rows still move. The run continues past a refusal; the
// envelope splits succeeded vs refused.
func TestSubtreeMoveRefusals(t *testing.T) {
	e := newEnv(t, model.W1Default)
	root := e.add(t, "root", nil).Key
	c1 := e.add(t, "c1", func(s *model.TaskSpec) { s.Parent = root }).Key
	c2 := e.add(t, "c2", func(s *model.TaskSpec) { s.Parent = root }).Key
	c3 := e.add(t, "c3", func(s *model.TaskSpec) { s.Parent = root }).Key
	gc := e.add(t, "gc", func(s *model.TaskSpec) { s.Parent = c2 }).Key
	placeIn(t, e, root, "ready", "a")
	placeIn(t, e, c1, "done", "a")
	placeIn(t, e, c2, "in_progress", "b") // held by someone else
	placeIn(t, e, c3, "ready", "a")
	placeIn(t, e, gc, "ready", "a")
	before := e.lastSeq(t)

	// Actor "a" moves the tree: c1's move is FORBIDDEN_TRANSITION (done
	// is final), c2's is NOT_ASSIGNEE (b holds it), and the root's is
	// CHILDREN_OPEN (c2 stays open — the container gate).
	rep, err := e.core.SubtreeMove(e.ctx(), e.board, root, "cancelled", "", "a")
	if err != nil {
		t.Fatalf("subtree move: %v", err)
	}
	if rep.Succeeded != 2 || rep.Refused != 3 {
		t.Fatalf("counts: succeeded=%d refused=%d, want 2/3: %+v", rep.Succeeded, rep.Refused, rep.Rows)
	}
	byKey := map[string]model.SubtreeRowResult{}
	for _, r := range rep.Rows {
		byKey[r.Key] = r
	}
	if r := byKey[c1]; r.OK || r.Code != model.CodeForbiddenTransition {
		t.Fatalf("c1 (terminal): %+v, want FORBIDDEN_TRANSITION", r)
	}
	if r := byKey[c2]; r.OK || r.Code != model.CodeNotAssignee {
		t.Fatalf("c2 (foreign claim): %+v, want NOT_ASSIGNEE", r)
	}
	if r := byKey[root]; r.OK || r.Code != model.CodeChildrenOpen {
		t.Fatalf("root (container gate): %+v, want CHILDREN_OPEN", r)
	}
	if r := byKey[c1]; r.From != "done" {
		t.Fatalf("c1 from = %q, want done (re-read at its turn)", r.From)
	}
	// The refused rows are untouched; the legal rows moved.
	if st := e.task(t, c1).Status; st != "done" {
		t.Fatalf("c1 status = %s, want done (untouched)", st)
	}
	if st := e.task(t, c2).Status; st != "in_progress" {
		t.Fatalf("c2 status = %s, want in_progress (untouched)", st)
	}
	if st := e.task(t, root).Status; st != "ready" {
		t.Fatalf("root status = %s, want ready (untouched — the container gate refused it)", st)
	}
	for _, k := range []string{c3, gc} {
		if st := e.task(t, k).Status; st != "cancelled" {
			t.Fatalf("%s status = %s, want cancelled", k, st)
		}
	}
	// Per-row events: two task-moved events (the rows that moved), the
	// rollup-ready on c2 (active parent — the reflex may not end it), and
	// the mutation-rejected record of the 409-class refusals (c1's
	// FORBIDDEN_TRANSITION and the root's CHILDREN_OPEN; c2's
	// NOT_ASSIGNEE is a 403 class — the rejection audit records 409 codes
	// only). The two unassigned rows that move also leave their
	// engagement records (the fallback-fired pick and its delivery
	// outcome — Ch 2 and Ch 1+3); those are per-row records, not batch
	// kinds.
	evs := e.events(t, before)
	var moved, rollupReady, rejected, fallbackFired, delivered, notReached int
	for _, ev := range evs {
		switch ev.Kind {
		case model.EventTaskMoved:
			moved++
		case model.EventRollupReady:
			rollupReady++
		case model.EventMutationRejected:
			rejected++
		case model.EventFallbackFired:
			fallbackFired++
		case model.EventDelivered:
			delivered++
		case model.EventNotReached:
			notReached++
		default:
			t.Fatalf("unexpected event kind %q", ev.Kind)
		}
	}
	if moved != 2 {
		t.Fatalf("task-moved events: got %d, want 2", moved)
	}
	if rollupReady != 1 {
		t.Fatalf("rollup-ready events: got %d, want 1 (c2 is active)", rollupReady)
	}
	if rejected != 2 {
		t.Fatalf("mutation-rejected events: got %d, want 2 (c1, root)", rejected)
	}
	// The two unassigned rows that move (c3, gc: ready → cancelled) fire
	// the fallback rung (Ch 2); the refused rows (c1, c2, root) do not
	// move, so they fire nothing.
	if fallbackFired != 2 {
		t.Fatalf("fallback-fired events: got %d, want 2 (c3, gc)", fallbackFired)
	}
	// Each of the two picks holds a channel (the fixture's roster is
	// connected), so both land as delivered acks; none is not-reached
	// (Ch 1+3, LIA-755).
	if delivered != 2 || notReached != 0 {
		t.Fatalf("delivery outcomes: delivered %d (want 2), not-reached %d (want 0)", delivered, notReached)
	}
}

// TestSubtreeMoveRollupIntact — the rollup law is not bypassed: a
// non-active parent whose children all end terminal completes ITSELF to
// the primary end status (done) via the reflex, before the bulk path
// reaches it — and the bulk move on that parent is then refused
// (terminal is final) and reported.
func TestSubtreeMoveRollupIntact(t *testing.T) {
	e := newEnv(t, model.W1Default)
	// Root stays in backlog (start role, no live claim): it may roll up.
	rootT := e.add(t, "root", nil)
	root := rootT.Key
	c1 := e.add(t, "c1", func(s *model.TaskSpec) { s.Parent = root }).Key
	e.move(t, c1, "ready", "", "a")

	rep, err := e.core.SubtreeMove(e.ctx(), e.board, root, "cancelled", "", "a")
	if err != nil {
		t.Fatalf("subtree move: %v", err)
	}
	if rep.Succeeded != 1 || rep.Refused != 1 {
		t.Fatalf("counts: succeeded=%d refused=%d, want 1/1: %+v", rep.Succeeded, rep.Refused, rep.Rows)
	}
	if st := e.task(t, c1).Status; st != "cancelled" {
		t.Fatalf("c1 status = %s, want cancelled", st)
	}
	// The reflex ended the parent at the primary end (done) — not the
	// requested status — and the bulk move on it was refused.
	if st := e.task(t, root).Status; st != "done" {
		t.Fatalf("root status = %s, want done (rolled up by the reflex)", st)
	}
	var rootRow model.SubtreeRowResult
	for _, r := range rep.Rows {
		if r.Key == root {
			rootRow = r
		}
	}
	if rootRow.OK || rootRow.Code != model.CodeForbiddenTransition {
		t.Fatalf("root row: %+v, want refused FORBIDDEN_TRANSITION", rootRow)
	}
	if rootRow.From != "done" {
		t.Fatalf("root from = %q, want done (the reflex moved it before its turn)", rootRow.From)
	}
}

// TestSubtreeMoveUnknownRoot — a missing root is NOT_FOUND, no partial run.
func TestSubtreeMoveUnknownRoot(t *testing.T) {
	e := newEnv(t, model.W1Default)
	_, err := e.core.SubtreeMove(e.ctx(), e.board, "T-99", "cancelled", "", "a")
	if code := e.code(t, err); code != model.CodeNotFound {
		t.Fatalf("got %s, want NOT_FOUND", code)
	}
}

// TestSubtreeMoveSingleRow — a root with no children is the plain move law
// with the envelope: one row, the same refusals a bare MoveTask gives.
func TestSubtreeMoveSingleRow(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "solo", nil).Key
	// Terminal is final: a done root's move is refused, envelope says so.
	e.move(t, key, "done", "evidence", "a")
	rep, err := e.core.SubtreeMove(e.ctx(), e.board, key, "cancelled", "", "a")
	if err != nil {
		t.Fatalf("subtree move: %v", err)
	}
	if rep.Succeeded != 0 || rep.Refused != 1 || len(rep.Rows) != 1 {
		t.Fatalf("report: %+v", rep)
	}
	if r := rep.Rows[0]; r.OK || r.Code != model.CodeForbiddenTransition || r.From != "done" {
		t.Fatalf("row: %+v, want refused FORBIDDEN_TRANSITION from done", r)
	}
}
