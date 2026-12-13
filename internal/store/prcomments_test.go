// SPDX-License-Identifier: AGPL-3.0-only

// prcomments_test.go — the pr_comment_cursors access (LIA-469,
// docs/github-integration.md): the unseeded read (nil, nil), the
// upsert round trip, and the advance (the seed's position is replaced
// by the cursor law's).
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestPRCommentCursorUnseeded(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	cur, err := GetPRCommentCursor(context.Background(), db, "t", "T-1", "42")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if cur != nil {
		t.Fatalf("unseeded pair returned a row: %+v", cur)
	}
}

func TestPRCommentCursorRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)

	if err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		return UpsertPRCommentCursorTx(ctx, tx, &PRCommentCursor{
			Board: "t", TaskKey: "T-1", PRRef: "42",
			IssueCursor: 100, ReviewCursor: 900, UpdatedAt: now,
		})
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	cur, err := GetPRCommentCursor(ctx, db, "t", "T-1", "42")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if cur == nil {
		t.Fatalf("seeded pair: nil row")
	}
	if cur.IssueCursor != 100 || cur.ReviewCursor != 900 {
		t.Fatalf("cursor = (issue %d, review %d), want (100, 900)", cur.IssueCursor, cur.ReviewCursor)
	}
	// The advance: the cursor law replaces the seeded position.
	if err := WriteTx(ctx, db, func(tx *sql.Tx) error {
		return UpsertPRCommentCursorTx(ctx, tx, &PRCommentCursor{
			Board: "t", TaskKey: "T-1", PRRef: "42",
			IssueCursor: 101, ReviewCursor: 900, UpdatedAt: now,
		})
	}); err != nil {
		t.Fatalf("advance: %v", err)
	}
	cur, err = GetPRCommentCursor(ctx, db, "t", "T-1", "42")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if cur.IssueCursor != 101 || cur.ReviewCursor != 900 {
		t.Fatalf("advanced cursor = (issue %d, review %d), want (101, 900)", cur.IssueCursor, cur.ReviewCursor)
	}
	// A different (board, task, PR) pair is its own row.
	if cur2, err := GetPRCommentCursor(ctx, db, "t", "T-1", "43"); err != nil {
		t.Fatalf("get other pair: %v", err)
	} else if cur2 != nil {
		t.Fatalf("other pair reads %v, want nil", cur2)
	}
}
