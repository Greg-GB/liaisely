// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// prune_test.go — the D5 delete-surface GC (plan M7 §4.6): a board that
// is deleted leaves per-board dispatcher state behind (rr pointer,
// review clocks, pending mentions, triage idempotency, per-board
// cursors). Those rows are inert — every rule iterates the live boards —
// but they leak, so the global-scope tick prunes them. The audit log
// (deliveries) is NEVER pruned, and the "*" cursor survives.
package dispatcher

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func seedPruneFixture(t *testing.T, st *State) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	// Board "keep" (still listed) and board "gone" (deleted) rows in
	// every per-board table, plus the global cursor and a delivery.
	stmts := []struct {
		table string
		args  []any
	}{
		{"cursors", []any{"*", 42}},
		{"cursors", []any{"gone", 17}},
		{"cursors", []any{"keep", 99}},
		{"rr", []any{"gone", 5}},
		{"rr", []any{"keep", 7}},
		{"review_since", []any{"gone", "T-1", textTime(now)}},
		{"review_since", []any{"keep", "T-2", textTime(now)}},
		{"pending", []any{"gone", "a", "T-1", 11, textTime(now), 0}},
		{"pending", []any{"keep", "a", "T-2", 12, textTime(now), 1}},
		{"triaged", []any{"gone", "T-1", 1, textTime(now)}},
		{"triaged", []any{"keep", "T-2", 2, textTime(now)}},
	}
	for _, s := range stmts {
		var err error
		switch s.table {
		case "cursors":
			_, err = st.DB.ExecContext(ctx,
				"INSERT INTO cursors (scope, seq) VALUES (?, ?)", s.args...)
		case "rr":
			_, err = st.DB.ExecContext(ctx,
				"INSERT INTO rr (board, agent_index) VALUES (?, ?)", s.args...)
		case "review_since":
			_, err = st.DB.ExecContext(ctx,
				"INSERT INTO review_since (board, task, since) VALUES (?, ?, ?)", s.args...)
		case "pending":
			_, err = st.DB.ExecContext(ctx,
				"INSERT INTO pending (board, agent, task, comment_id, ts, attempts) VALUES (?, ?, ?, ?, ?, ?)", s.args...)
		case "triaged":
			_, err = st.DB.ExecContext(ctx,
				"INSERT INTO triaged (board, task, seq, ts) VALUES (?, ?, ?, ?)", s.args...)
		}
		if err != nil {
			t.Fatalf("seed %s: %v", s.table, err)
		}
	}
	// One delivery row for the GONE board: the audit log outlives boards.
	if _, err := st.RecordDelivery(ctx, Delivery{
		Rule: RuleReviewStale, Board: "gone", Task: "T-1", Agent: "a",
		Status: Delivered, Detail: "evidence", Ts: now,
	}); err != nil {
		t.Fatalf("seed delivery: %v", err)
	}
}

func pruneCount(t *testing.T, st *State, table, where string, args ...any) int {
	t.Helper()
	var n int
	if err := st.DB.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM "+table+" WHERE "+where, args...).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func TestPruneGoneBoards(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "st.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	seedPruneFixture(t, st)

	// Sanity: both boards are present everywhere.
	if n := pruneCount(t, st, "rr", "1=1"); n != 2 {
		t.Fatalf("fixture rr rows = %d, want 2", n)
	}

	if err := st.PruneGoneBoards(ctx, []string{"keep"}); err != nil {
		t.Fatalf("prune: %v", err)
	}

	// Everything for "gone" is gone, in every per-board table.
	for _, table := range []string{"rr", "review_since", "pending", "triaged"} {
		if n := pruneCount(t, st, table, "board = ?", "gone"); n != 0 {
			t.Fatalf("%s rows for deleted board: %d, want 0", table, n)
		}
	}
	if n := pruneCount(t, st, "cursors", "scope = ?", "gone"); n != 0 {
		t.Fatalf("per-board cursor for deleted board: %d, want 0", n)
	}

	// Everything for "keep" survived, untouched.
	for _, table := range []string{"rr", "review_since", "pending", "triaged"} {
		if n := pruneCount(t, st, table, "board = ?", "keep"); n != 1 {
			t.Fatalf("%s rows for live board: %d, want 1", table, n)
		}
	}
	if n := pruneCount(t, st, "cursors", "1=1"); n != 2 {
		t.Fatalf("cursors after prune = %d, want 2 (* + keep)", n)
	}
	if seq, ok := st.Cursor(ctx, "keep"); !ok || seq != 99 {
		t.Fatalf("keep cursor = %d (ok=%v), want 99", seq, ok)
	}

	// The audit log is never pruned: the delivery for the deleted board
	// still exists.
	d, ok, err := st.LastDelivery(ctx, RuleReviewStale, "gone", "T-1", "a")
	if err != nil {
		t.Fatalf("last delivery: %v", err)
	}
	if !ok || d.Status != Delivered {
		t.Fatalf("delivery for deleted board was pruned (ok=%v, status=%s); the audit log is reconstructable forever", ok, d.Status)
	}
}

// Zero boards: every per-board row goes, the "*" cursor and the delivery
// log stay. (Empty NOT IN lists are invalid SQL — this pins the guard.)
func TestPruneGoneBoards_NoBoards(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "st.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	seedPruneFixture(t, st)

	if err := st.PruneGoneBoards(context.Background(), nil); err != nil {
		t.Fatalf("prune with no boards: %v", err)
	}
	for _, table := range []string{"rr", "review_since", "pending", "triaged"} {
		if n := pruneCount(t, st, table, "1=1"); n != 0 {
			t.Fatalf("%s rows with zero boards: %d, want 0", table, n)
		}
	}
	if n := pruneCount(t, st, "cursors", "1=1"); n != 1 {
		t.Fatalf("cursors with zero boards = %d, want 1 (only *)", n)
	}
}
