// SPDX-License-Identifier: AGPL-3.0-only

// prverdict_test.go — the review-verdict columns on pr_facts (M11,
// LIA-128, docs/github-integration.md §8): the round trip
// (upsert → read back through every read path) and the board-wide list's
// ordering and board scoping.
package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/store"
)

func upsertFact(t *testing.T, db *store.DB, r *store.PRFactRow) {
	t.Helper()
	if err := store.WriteTx(context.Background(), db,
		func(tx *sql.Tx) error { return store.UpsertPRFactTx(context.Background(), tx, r) }); err != nil {
		t.Fatalf("upsert %+v: %v", r, err)
	}
}

func newStore(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "verdict.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// TestPRVerdictRoundTrip: the verdict pair rides the upsert and comes back
// through GetPRFact and ListPRFacts, and a whole-row upsert replaces it.
func TestPRVerdictRoundTrip(t *testing.T) {
	db := newStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)

	upsertFact(t, db, &store.PRFactRow{
		Board: "b", TaskKey: "B-1", PRRef: "7", State: "open",
		LastReported: now, ReportedBy: "a1",
		ReviewVerdict: "fail", ReviewNote: "comment 222 on LIA-63",
	})

	got, err := store.GetPRFact(ctx, db, "b", "B-1", "7")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got == nil {
		t.Fatal("fact row missing")
	}
	if got.ReviewVerdict != "fail" || got.ReviewNote != "comment 222 on LIA-63" {
		t.Fatalf("verdict round trip: %+v", got)
	}

	rows, err := store.ListPRFacts(ctx, db, "b", "B-1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 1 || rows[0].ReviewVerdict != "fail" || rows[0].ReviewNote != "comment 222 on LIA-63" {
		t.Fatalf("list round trip: %+v", rows)
	}

	// The upsert is whole-row (the store knows rows; the orthogonality law
	// is the engine's — it pre-fills the untouched halves from the old row
	// before upserting, pinned in the logic tests).
	upsertFact(t, db, &store.PRFactRow{
		Board: "b", TaskKey: "B-1", PRRef: "7", State: "merged",
		MergedAt: &now, MergeCommit: "abc1234",
		LastReported: now, ReportedBy: "board-poller",
		ReviewVerdict: "fail", ReviewNote: "comment 222 on LIA-63",
	})
	got, err = store.GetPRFact(ctx, db, "b", "B-1", "7")
	if err != nil {
		t.Fatalf("get after state upsert: %v", err)
	}
	if got.State != "merged" || got.MergeCommit != "abc1234" {
		t.Fatalf("state upsert: %+v", got)
	}
	if got.ReviewVerdict != "fail" || got.ReviewNote != "comment 222 on LIA-63" {
		t.Fatalf("state upsert touched the verdict: %+v", got)
	}
}

// TestListPRFactsForBoard: every fact on the board (by task key then PR
// ref, deterministic), scoped to the board — another board's facts never
// leak in.
func TestListPRFactsForBoard(t *testing.T) {
	db := newStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)

	// Insert out of order on purpose: the read must sort.
	upsertFact(t, db, &store.PRFactRow{
		Board: "a", TaskKey: "A-2", PRRef: "9", State: "open",
		LastReported: now, ReportedBy: "a1",
	})
	upsertFact(t, db, &store.PRFactRow{
		Board: "a", TaskKey: "A-1", PRRef: "8", State: "open",
		LastReported: now, ReportedBy: "a1",
		ReviewVerdict: "fail", ReviewNote: "findings on A-1",
	})
	upsertFact(t, db, &store.PRFactRow{
		Board: "a", TaskKey: "A-1", PRRef: "7", State: "open",
		LastReported: now, ReportedBy: "a1",
	})
	upsertFact(t, db, &store.PRFactRow{
		Board: "b", TaskKey: "B-1", PRRef: "1", State: "open",
		LastReported: now, ReportedBy: "b1",
		ReviewVerdict: "pass", ReviewNote: "clean",
	})

	rows, err := store.ListPRFactsForBoard(ctx, db, "a")
	if err != nil {
		t.Fatalf("list board a: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("board a: want 3 facts (board b's excluded), got %d: %+v", len(rows), rows)
	}
	want := [][2]string{{"A-1", "7"}, {"A-1", "8"}, {"A-2", "9"}}
	for i, w := range want {
		if rows[i].TaskKey != w[0] || rows[i].PRRef != w[1] {
			t.Fatalf("order at %d: got (%s, %s), want (%s, %s)",
				i, rows[i].TaskKey, rows[i].PRRef, w[0], w[1])
		}
	}
	if rows[1].ReviewVerdict != "fail" || rows[1].ReviewNote != "findings on A-1" {
		t.Fatalf("verdict fields: %+v", rows[1])
	}

	// A board with no facts: empty, not an error.
	none, err := store.ListPRFactsForBoard(ctx, db, "zz")
	if err != nil {
		t.Fatalf("list empty board: %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("empty board must list no facts: %+v", none)
	}
}
