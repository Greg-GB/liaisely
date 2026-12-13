// SPDX-License-Identifier: AGPL-3.0-only

// thread_reads_test.go — the thread-read watermark (schema v35,
// LIA-681): the monotonic upsert, the actor-scoped read, and the
// task-delete cascade.
package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func openReadsTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "reads.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	mustBoard(t, db, "t")
	return db
}

// insertTaskRaw creates a minimal task row and returns its id.
func insertTaskRaw(t *testing.T, db *DB, key string) int64 {
	t.Helper()
	ctx := context.Background()
	res, err := db.ExecContext(ctx,
		`INSERT INTO tasks (board, key, title, description, status, assignee,
		                   labels_json, artifacts_json, claim_expires_at,
		                   created_by, updated_by, created_at, updated_at)
		 VALUES ('t', ?, 'title', '', 'ready', '', '[]', '[]',
		         ?, 'setup', 'setup', ?, ?)`,
		key, nowText(time.Now().Add(time.Hour)), nowText(time.Now()), nowText(time.Now()))
	if err != nil {
		t.Fatalf("insert task: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("last insert id: %v", err)
	}
	return id
}

func TestThreadReadWatermarkMonotonic(t *testing.T) {
	db := openReadsTestDB(t)
	ctx := context.Background()
	id := insertTaskRaw(t, db, "T-1")

	// The watermark only ever advances: a re-read at an earlier comment
	// point never moves it back.
	if err := UpsertThreadRead(ctx, db, id, "pi", 10, time.Now()); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := UpsertThreadRead(ctx, db, id, "pi", 3, time.Now()); err != nil {
		t.Fatalf("upsert back: %v", err)
	}
	got, err := ThreadReadsForActor(ctx, db, []int64{id}, "pi")
	if err != nil {
		t.Fatalf("reads: %v", err)
	}
	if got[id] != 10 {
		t.Fatalf("watermark moved back: got %d, want 10 (monotonic)", got[id])
	}
	// ...and it does advance on a further read.
	if err := UpsertThreadRead(ctx, db, id, "pi", 25, time.Now()); err != nil {
		t.Fatalf("upsert forward: %v", err)
	}
	got, _ = ThreadReadsForActor(ctx, db, []int64{id}, "pi")
	if got[id] != 25 {
		t.Fatalf("watermark: got %d, want 25", got[id])
	}
}

func TestThreadReadsForActor(t *testing.T) {
	db := openReadsTestDB(t)
	ctx := context.Background()
	id1 := insertTaskRaw(t, db, "T-1")
	id2 := insertTaskRaw(t, db, "T-2")

	if err := UpsertThreadRead(ctx, db, id1, "pi", 7, time.Now()); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := UpsertThreadRead(ctx, db, id1, "hermes", 2, time.Now()); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	// id2 is unread by both.

	got, err := ThreadReadsForActor(ctx, db, []int64{id1, id2}, "pi")
	if err != nil {
		t.Fatalf("reads: %v", err)
	}
	if len(got) != 1 || got[id1] != 7 {
		t.Fatalf("pi's reads: %+v, want only id1->7", got)
	}
	// The other actor's watermark is separate.
	got, _ = ThreadReadsForActor(ctx, db, []int64{id1, id2}, "hermes")
	if len(got) != 1 || got[id1] != 2 {
		t.Fatalf("hermes's reads: %+v, want only id1->2", got)
	}
	// No actor / no ids: the empty map, no query.
	if got, _ = ThreadReadsForActor(ctx, db, []int64{id1}, ""); len(got) != 0 {
		t.Fatalf("empty actor: %+v, want empty", got)
	}
	if got, _ = ThreadReadsForActor(ctx, db, nil, "pi"); len(got) != 0 {
		t.Fatalf("no ids: %+v, want empty", got)
	}
}

func TestThreadReadCascadeOnTaskDelete(t *testing.T) {
	db := openReadsTestDB(t)
	ctx := context.Background()
	// The W1 workflow board: "done" is a terminal role (the DeleteTask
	// law: terminal rows are deletable).
	mkBoard(t, db, "w1")
	id := mkTask(t, db, "w1", "T-1", "done", nil)
	if err := UpsertThreadRead(ctx, db, id, "pi", 5, time.Now()); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	// The task-delete cascade drops the watermark row.
	if err := DeleteTask(ctx, db, "w1", "T-1", "tester"); err != nil {
		t.Fatalf("delete task: %v", err)
	}
	n, err := ThreadReadCount(ctx, db, id)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("watermark survived the task delete: %d rows", n)
	}
}
