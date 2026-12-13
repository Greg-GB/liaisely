// SPDX-License-Identifier: AGPL-3.0-only

// container_test.go — the container law (M13, LIA-342). A task that HAS
// children (any row whose parent points at it) cannot reach an end role
// while any child is not itself in an end role (done or cancelled — a
// cancelled child counts as closed). The refusal is the named key
// CHILDREN_OPEN at the same choke point as the note gate: the done verb,
// the reviewer's approve, a blocked row's terminal exit, and the
// operator's forced move. The ordered flag: creating a child of an
// ordered parent auto-blocks it on the newest existing sibling (creation
// order becomes run order). The read: task get on a parent carries
// children_total / children_closed (nil for a task with no children).
package logic

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// addChild creates a child of parent under actor "setup" (the harness's
// default) and returns its key.
func addChild(t *testing.T, e *env, parent, title string) string {
	t.Helper()
	return e.add(t, title, func(s *model.TaskSpec) { s.Parent = parent }).Key
}

// closeChild moves a leaf child through the workflow to done.
func closeChild(t *testing.T, e *env, key, actor string) {
	t.Helper()
	e.move(t, key, "ready", "", actor)
	e.move(t, key, "in_progress", "", actor)
	e.done(t, key, "child done", actor)
}

// TestContainerGateDoneVerb — the done verb is the choke point: a parent
// with an open child is refused with the named key (the row unmoved);
// once the child closes, the done succeeds.
func TestContainerGateDoneVerb(t *testing.T) {
	e := newEnv(t, model.W1Default)
	parent := e.add(t, "c: done verb", nil).Key
	child := addChild(t, e, parent, "c: done verb child")
	e.move(t, parent, "ready", "", "a")
	e.move(t, parent, "in_progress", "", "a")
	_, err := e.core.Done(e.ctx(), e.board, parent, "evidence", nil, "a")
	if code := e.code(t, err); code != model.CodeChildrenOpen {
		t.Fatalf("done with an open child: got %s", code)
	}
	if got := e.task(t, parent); got.Status != "in_progress" {
		t.Fatalf("refused done must not move the row: got %s", got.Status)
	}
	closeChild(t, e, child, "b")
	if out := e.done(t, parent, "evidence", "a"); out.Status != "done" {
		t.Fatalf("done after the child closed: got %s", out.Status)
	}
}

// TestContainerGateApprove — the reviewer's approve is the same choke
// point: refused while a child is open, succeeds once the child closes.
// The board is review-gated with a reviewer on the parent: the rollup
// reflex then emits rollup-ready (it never ends a review-gated parent),
// so the parent sits in review until the approve.
func TestContainerGateApprove(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	parent := e.add(t, "c: approve", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
	child := addChild(t, e, parent, "c: approve child")
	e.move(t, parent, "ready", "", "dave")
	e.move(t, parent, "in_progress", "", "dave")
	e.move(t, parent, "review", "v1", "dave")
	_, err := e.core.Approve(e.ctx(), e.board, parent, "lgtm", nil, "carol")
	if code := e.code(t, err); code != model.CodeChildrenOpen {
		t.Fatalf("approve with an open child: got %s", code)
	}
	if got := e.task(t, parent); got.Status != "review" {
		t.Fatalf("refused approve must not move the row: got %s", got.Status)
	}
	closeChild(t, e, child, "dave2")
	if out, err := e.core.Approve(e.ctx(), e.board, parent, "lgtm", nil, "carol"); err != nil {
		t.Fatalf("approve after the child closed: %v", err)
	} else if out.Status != "done" {
		t.Fatalf("approve after the child closed: got %s", out.Status)
	}
}

// TestContainerGateMoveIntoEnd — a plain workflow move into the second
// end role (cancelled) is the same choke point.
func TestContainerGateMoveIntoEnd(t *testing.T) {
	e := newEnv(t, model.W1Default)
	parent := e.add(t, "c: move into end", nil).Key
	child := addChild(t, e, parent, "c: move into end child")
	e.move(t, parent, "ready", "", "a")
	e.move(t, parent, "in_progress", "", "a")
	if code := e.mustMove(t, parent, "cancelled", "no longer needed", "a"); code != model.CodeChildrenOpen {
		t.Fatalf("move into cancelled with an open child: got %s", code)
	}
	if got := e.task(t, parent); got.Status != "in_progress" {
		t.Fatalf("refused move must not move the row: got %s", got.Status)
	}
	closeChild(t, e, child, "b")
	if out := e.move(t, parent, "cancelled", "no longer needed", "a"); out.Status != "cancelled" {
		t.Fatalf("move into cancelled after the child closed: got %s", out.Status)
	}
}

// TestContainerGateBlockedExit — a blocked row's terminal exit is the
// same choke point: blocked → done is refused while a child is open.
// The board is review-gated with a reviewer on the parent so the rollup
// reflex (which would otherwise complete the parent when the last child
// closes) stays out of the way.
func TestContainerGateBlockedExit(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	parent := e.add(t, "c: blocked exit", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
	child := addChild(t, e, parent, "c: blocked exit child")
	e.move(t, parent, "ready", "", "a")
	e.move(t, parent, "in_progress", "", "a")
	e.move(t, parent, "blocked", "waiting on ops", "a")
	if code := e.mustMove(t, parent, "done", "evidence", "a"); code != model.CodeChildrenOpen {
		t.Fatalf("blocked→done with an open child: got %s", code)
	}
	closeChild(t, e, child, "b")
	if out := e.move(t, parent, "done", "evidence", "a"); out.Status != "done" {
		t.Fatalf("blocked→done after the child closed: got %s", out.Status)
	}
}

// TestContainerGateOperator — the operator's forced move is the same
// choke point (the evidence laws bind the operator): refused while a
// child is open, succeeds once the child closes.
func TestContainerGateOperator(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedOperator(t, e, "boss")
	parent := e.add(t, "c: operator", nil).Key
	child := addChild(t, e, parent, "c: operator child")
	e.move(t, parent, "ready", "", "a")
	e.move(t, parent, "in_progress", "", "a")
	if code := e.mustMove(t, parent, "done", "evidence", "boss"); code != model.CodeChildrenOpen {
		t.Fatalf("operator forced done with an open child: got %s", code)
	}
	closeChild(t, e, child, "a2")
	if out := e.move(t, parent, "done", "evidence", "boss"); out.Status != "done" {
		t.Fatalf("operator forced done after the child closed: got %s", out.Status)
	}
}

// TestContainerGateCancelledChildClosed — a cancelled child counts as
// closed: every child in an end role (done OR cancelled) un-gates the
// parent.
func TestContainerGateCancelledChildClosed(t *testing.T) {
	e := newEnv(t, model.W1Default)
	parent := e.add(t, "c: cancelled child", nil).Key
	c1 := addChild(t, e, parent, "c: cc1")
	c2 := addChild(t, e, parent, "c: cc2")
	e.move(t, parent, "ready", "", "a")
	e.move(t, parent, "in_progress", "", "a")
	closeChild(t, e, c1, "b") // done
	e.move(t, c2, "ready", "", "b")
	e.move(t, c2, "in_progress", "", "b")
	e.move(t, c2, "cancelled", "dropped", "b") // cancelled counts closed
	if out := e.done(t, parent, "evidence", "a"); out.Status != "done" {
		t.Fatalf("done with one done + one cancelled child: got %s", out.Status)
	}
}

// TestContainerGateNoChildren — a task with zero children is
// byte-for-byte today: the done move succeeds (the gate is vacuous).
func TestContainerGateNoChildren(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "c: no children", nil).Key
	e.move(t, key, "ready", "", "a")
	e.move(t, key, "in_progress", "", "a")
	if out := e.done(t, key, "evidence", "a"); out.Status != "done" {
		t.Fatalf("done on a childless row: got %s", out.Status)
	}
}

// TestContainerGateSubtreeMove — the subtree move rides the full per-row
// MoveTask law, so the gate applies row by row. Post-order closes the
// children first, so the ROOT's own turn sees every child closed and the
// gate passes: an ACTIVE parent (the rollup reflex stays out — it only
// ends an ownerless, un-gated parent) moves with its children.
func TestContainerGateSubtreeMove(t *testing.T) {
	e := newEnv(t, model.W1Default)
	parent := e.add(t, "c: subtree", nil).Key
	c1 := addChild(t, e, parent, "c: sub c1")
	c2 := addChild(t, e, parent, "c: sub c2")
	e.move(t, parent, "ready", "", "a")
	e.move(t, parent, "in_progress", "", "a")
	rep, err := e.core.SubtreeMove(e.ctx(), e.board, parent, "done", "evidence", "a")
	if err != nil {
		t.Fatalf("subtree move: %v", err)
	}
	if rep.Succeeded != 3 || rep.Refused != 0 {
		t.Fatalf("subtree report: succeeded=%d refused=%d, want 3/0 (children close first; the root's gate passes)", rep.Succeeded, rep.Refused)
	}
	for _, key := range []string{parent, c1, c2} {
		if got := e.task(t, key); got.Status != "done" {
			t.Fatalf("row %s must sit in done: got %s", key, got.Status)
		}
	}
}

// TestContainerGateSubtreeRollup — the same per-row law from the other
// side: a BACKLOG parent (ownerless, un-gated) is completed by the rollup
// reflex when its last child closes, BEFORE its own subtree turn — its
// turn is then refused, terminal is final, and the container is still
// complete (done).
func TestContainerGateSubtreeRollup(t *testing.T) {
	e := newEnv(t, model.W1Default)
	parent := e.add(t, "c: subtree rollup", nil).Key
	addChild(t, e, parent, "c: sr c1")
	addChild(t, e, parent, "c: sr c2")
	rep, err := e.core.SubtreeMove(e.ctx(), e.board, parent, "done", "evidence", "a")
	if err != nil {
		t.Fatalf("subtree move: %v", err)
	}
	if rep.Succeeded != 2 || rep.Refused != 1 {
		t.Fatalf("subtree report: succeeded=%d refused=%d, want 2/1 (the children close; the root's turn is refused — the rollup already ended it)", rep.Succeeded, rep.Refused)
	}
	if got := e.task(t, parent); got.Status != "done" {
		t.Fatalf("the rollup must have completed the root: got %s", got.Status)
	}
}

// TestOrderedContainerChain — an ordered parent wires each new child
// behind the NEWEST existing sibling: creation order becomes run order.
// The first child is unblocked; c2 is blocked on c1 (not claimable
// while c1 is open); c3 is blocked on c2. Closing c1 unblocks c2.
func TestOrderedContainerChain(t *testing.T) {
	e := newEnv(t, model.W1Default)
	parent := e.add(t, "c: ordered", func(s *model.TaskSpec) { s.Ordered = true }).Key
	if got := e.task(t, parent); !got.Ordered {
		t.Fatalf("ordered flag must round-trip on the read")
	}
	c1 := addChild(t, e, parent, "c: o1")
	c2 := addChild(t, e, parent, "c: o2")
	c3 := addChild(t, e, parent, "c: o3")
	if got := e.task(t, c1); len(got.BlockedBy) != 0 {
		t.Fatalf("first child must have no auto-blockers: %v", got.BlockedBy)
	}
	if got := e.task(t, c2); len(got.BlockedBy) != 1 || got.BlockedBy[0] != c1 {
		t.Fatalf("c2 must be blocked on c1: %v", got.BlockedBy)
	}
	if got := e.task(t, c3); len(got.BlockedBy) != 1 || got.BlockedBy[0] != c2 {
		t.Fatalf("c3 must be blocked on c2 (the newest sibling): %v", got.BlockedBy)
	}
	// c2 cannot advance while its blocker c1 is open — not even to ready
	// (a task with open blockers is not claimable, and the ready move
	// carries the same law).
	if code := e.mustMove(t, c2, "ready", "", "a"); code != model.CodeNotReady {
		t.Fatalf("move c2 to ready behind open c1: got %s", code)
	}
	// Closing c1 releases c2 to ready (the dependency-release reflex: a
	// start-role dependent whose blockers are all terminal moves to the
	// ready role).
	closeChild(t, e, c1, "b")
	if got := e.task(t, c2); got.Status != "ready" {
		t.Fatalf("c2 must be released to ready when c1 closes: got %s", got.Status)
	}
	// And it is claimable now.
	if res, err := e.core.ClaimTask(e.ctx(), e.board, c2, "a"); err != nil {
		t.Fatalf("claim c2 after c1 closed: %v", err)
	} else if res.Task.Status != "in_progress" {
		t.Fatalf("claimed c2 must sit in the active role: got %s", res.Task.Status)
	}
}

// TestOrderedContainerDefaultOff — a parent without the ordered flag
// (the default) auto-blocks nothing: siblings are independent.
func TestOrderedContainerDefaultOff(t *testing.T) {
	e := newEnv(t, model.W1Default)
	parent := e.add(t, "c: unordered", nil).Key
	if got := e.task(t, parent); got.Ordered {
		t.Fatalf("ordered must default to false")
	}
	c1 := addChild(t, e, parent, "c: u1")
	c2 := addChild(t, e, parent, "c: u2")
	if got := e.task(t, c1); len(got.BlockedBy) != 0 {
		t.Fatalf("default parent must not auto-block: %v", got.BlockedBy)
	}
	if got := e.task(t, c2); len(got.BlockedBy) != 0 {
		t.Fatalf("default parent must not auto-block: %v", got.BlockedBy)
	}
	// And c2 is claimable straight away (no open sibling blocker).
	e.move(t, c2, "ready", "", "a")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, c2, "a"); err != nil {
		t.Fatalf("claim c2 under a default parent: %v", err)
	}
}

// TestContainerReadCounts — task get on a parent carries children_total
// and children_closed (a child in an end role counts as closed); a task
// with no children carries neither (byte-for-byte).
func TestContainerReadCounts(t *testing.T) {
	e := newEnv(t, model.W1Default)
	parent := e.add(t, "c: counts", nil).Key
	c1 := addChild(t, e, parent, "c: n1")
	c2 := addChild(t, e, parent, "c: n2")
	addChild(t, e, parent, "c: n3")
	st, err := e.core.GetTask(e.ctx(), e.board, parent, "")
	if err != nil {
		t.Fatalf("get parent: %v", err)
	}
	if st.Task.ChildrenTotal == nil || *st.Task.ChildrenTotal != 3 {
		t.Fatalf("children_total = %v, want 3", st.Task.ChildrenTotal)
	}
	if st.Task.ChildrenClosed == nil || *st.Task.ChildrenClosed != 0 {
		t.Fatalf("children_closed = %v, want 0", st.Task.ChildrenClosed)
	}
	// A done child and a cancelled child both count as closed.
	closeChild(t, e, c1, "a")
	e.move(t, c2, "ready", "", "b")
	e.move(t, c2, "in_progress", "", "b")
	e.move(t, c2, "cancelled", "dropped", "b")
	st2, err := e.core.GetTask(e.ctx(), e.board, parent, "")
	if err != nil {
		t.Fatalf("get parent again: %v", err)
	}
	if st2.Task.ChildrenTotal == nil || *st2.Task.ChildrenTotal != 3 {
		t.Fatalf("children_total = %v, want 3", st2.Task.ChildrenTotal)
	}
	if st2.Task.ChildrenClosed == nil || *st2.Task.ChildrenClosed != 2 {
		t.Fatalf("children_closed = %v, want 2 (one done + one cancelled)", st2.Task.ChildrenClosed)
	}
	// A leaf carries neither field (byte-for-byte).
	leaf, err := e.core.GetTask(e.ctx(), e.board, c1, "")
	if err != nil {
		t.Fatalf("get leaf: %v", err)
	}
	if leaf.Task.ChildrenTotal != nil || leaf.Task.ChildrenClosed != nil {
		t.Fatalf("leaf must not carry container counts: total=%v closed=%v",
			leaf.Task.ChildrenTotal, leaf.Task.ChildrenClosed)
	}
}
