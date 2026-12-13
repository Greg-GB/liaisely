// SPDX-License-Identifier: AGPL-3.0-only

// account_test.go — the mode B engine pins (M12 #3, LIA-153,
// docs/product-direction.md §5): a board an account creates is owned
// by it (the per-board membership law), the owner is filled on the
// board reads, the liveness-skip law keeps accounts out of the worker
// roster — and an account is NOT board-wide authority (the operator
// bypass reads the agents table, which never carries an account row).
package logic

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// seedAccount registers a mode B account (M12 #3, LIA-153). The
// account row is the seam: the auth chokepoint resolves the account
// token to this name before the engine sees it, so the engine keys the
// account law off the accounts table (store.IsAccount), never the
// agents table.
func seedAccount(t *testing.T, e *env, name string) {
	t.Helper()
	token, err := store.MintToken()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if _, err := store.CreateAccount(e.ctx(), e.core.db, name, token, e.clock.Now()); err != nil {
		t.Fatalf("seed account %s: %v", name, err)
	}
}

// agentsRows counts the roster rows matching name ("" = none).
func agentsRows(t *testing.T, e *env, name string) int {
	t.Helper()
	var n int
	if err := e.core.db.QueryRow("SELECT COUNT(*) FROM agents WHERE name = ?", name).Scan(&n); err != nil {
		t.Fatalf("count agents: %v", err)
	}
	return n
}

func TestAccountCreatesOwnedBoard(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedAccount(t, e, "alice")

	out, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: "owned", Name: "owned", Prefix: "O", Workflow: model.W1Default,
	}, "alice")
	if err != nil {
		t.Fatalf("account creates board: %v", err)
	}
	if out.Owner != "alice" {
		t.Fatalf("the created board is owned by its account creator; owner = %q", out.Owner)
	}
	// The ownership row is the token routes' per-board ACL seam.
	owner, err := store.BoardOwner(e.ctx(), e.core.db, "owned")
	if err != nil || owner != "alice" {
		t.Fatalf("ownership row = %q, %v; want alice", owner, err)
	}

	// The board log carries the board-owned event beside
	// board-created, stamped by the account (the engine stamps the
	// actor; no caller decides it).
	page, err := e.core.WaitEvents(e.ctx(), "owned", 0, 0)
	if err != nil {
		t.Fatalf("owned board events: %v", err)
	}
	var created, ownedEv *model.Event
	for i := range page.Items {
		switch page.Items[i].Kind {
		case model.EventBoardCreated:
			created = &page.Items[i]
		case model.EventBoardOwned:
			ownedEv = &page.Items[i]
		}
	}
	if created == nil || ownedEv == nil {
		t.Fatalf("board log must carry board-created + board-owned, got %+v", page.Items)
	}
	if created.Actor != "alice" || ownedEv.Actor != "alice" {
		t.Fatalf("board events actor = %q/%q, want alice/alice", created.Actor, ownedEv.Actor)
	}
	// Liveness-skip: the account is a human, not a worker — no
	// roster row, no per-board touch (no who entry, no wake
	// eligibility).
	if n := agentsRows(t, e, "alice"); n != 0 {
		t.Fatalf("an account must leave no agents-table row, got %d", n)
	}
}

func TestAccountOwnerOnBoardReads(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedAccount(t, e, "alice")
	if _, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: "owned", Name: "owned", Prefix: "O", Workflow: model.W1Default,
	}, "alice"); err != nil {
		t.Fatalf("create owned: %v", err)
	}

	b, err := e.core.GetBoard(e.ctx(), "owned")
	if err != nil {
		t.Fatalf("get owned: %v", err)
	}
	if b.Owner != "alice" {
		t.Fatalf("GetBoard owner = %q, want alice", b.Owner)
	}
	// The env's board (created by a non-account actor) has no owner —
	// a mode A board, and the JSON omits the field in that case.
	b2, err := e.core.GetBoard(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("get env board: %v", err)
	}
	if b2.Owner != "" {
		t.Fatalf("a mode A board has no owner, got %q", b2.Owner)
	}
	list, err := e.core.ListBoards(e.ctx())
	if err != nil {
		t.Fatalf("list boards: %v", err)
	}
	owners := map[string]string{}
	for _, bb := range list {
		owners[bb.Key] = bb.Owner
	}
	if owners["owned"] != "alice" || owners[e.board] != "" {
		t.Fatalf("ListBoards owners = %v, want owned->alice, env board -> empty", owners)
	}
}

func TestAccountLivenessSkip(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedAccount(t, e, "alice")
	if err := e.core.TouchAgent(e.ctx(), e.board, "alice"); err != nil {
		t.Fatalf("touch account: %v", err)
	}
	if n := agentsRows(t, e, "alice"); n != 0 {
		t.Fatalf("an account takes no part in liveness: %d agents row(s)", n)
	}
	// A real worker still lands a roster row: the skip is the
	// account kind, not a global off-switch.
	if err := e.core.TouchAgent(e.ctx(), e.board, "worker1"); err != nil {
		t.Fatalf("touch worker: %v", err)
	}
	if n := agentsRows(t, e, "worker1"); n != 1 {
		t.Fatalf("worker roster rows = %d, want 1", n)
	}
}

// TestAccountIsNotOperatorAuthority — the operator bypass law reads the
// agents table; an account row is never there, so an account gets no
// forced transitions and no assignee exemption: the account's move of a
// HELD row (another agent's claim) is refused exactly as a worker's is
// (NOT_ASSIGNEE — the work-loss protocol), while the same move by a real
// operator forces through.
func TestAccountIsNotOperatorAuthority(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedAccount(t, e, "alice")
	seedOperator(t, e, "op")

	key := e.add(t, "row", nil).Key
	e.move(t, key, "ready", "", "w1")
	e.claim(t, "w1") // w1 holds the row

	// The account is not the assignee: the work-loss protocol binds it
	// exactly as a worker — no forced transition, no exemption.
	_, err := e.core.MoveTask(e.ctx(), e.board, key, "done", "ops", nil, "alice")
	if code := e.code(t, err); code != model.CodeNotAssignee {
		t.Fatalf("an account has no assignee exemption; refused with %q, want NOT_ASSIGNEE", code)
	}

	// Control: the same move by a real operator forces through (the
	// exemption is the operator class alone).
	if _, err := e.core.MoveTask(e.ctx(), e.board, key, "done", "ops", nil, "op"); err != nil {
		t.Fatalf("operator forced move: %v", err)
	}
}
