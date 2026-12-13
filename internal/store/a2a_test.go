// SPDX-License-Identifier: AGPL-3.0-only

// a2a_test.go — the LIA-421 store pins for the A2A join table
// (a2a.go): creation + read, list filters + cursor pagination, the OCC
// update law (version bump on success, ErrA2AConcurrentModification on a
// moved version, ErrA2ATaskNotFound on a missing row), history append,
// the no-OCC bridge state write, counts, and the board-key join (the
// tasks.a2a_id column).
package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/store"
)

func seedA2ATask(t *testing.T, db *store.DB, id, state string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	err := store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		return store.CreateA2ATask(ctx, tx, &store.A2ATaskRow{
			A2AID: id, ContextID: "ctx-1", Board: "b", TaskKey: "B-1",
			StatusState: state, StatusAt: now, UserMessage: `{"role":"user","parts":[{"text":"hi"}]}`,
			Version: 1, CreatedAt: now,
		})
	})
	if err != nil {
		t.Fatalf("create a2a task: %v", err)
	}
}

// TestCreateAndGetA2ATask — create + read round-trip; a missing id is
// (nil, nil), not an error.
func TestCreateAndGetA2ATask(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/a2a.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	seedA2ATask(t, db, "a2a-1", "submitted")
	got, err := store.GetA2ATask(ctx, db, "a2a-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got == nil {
		t.Fatalf("get returned nil for a created row")
	}
	if got.A2AID != "a2a-1" || got.StatusState != "submitted" || got.ContextID != "ctx-1" || got.Version != 1 {
		t.Fatalf("row round-trip mismatch: %+v", got)
	}
	if len(got.History) != 1 || got.History[0] != `{"role":"user","parts":[{"text":"hi"}]}` {
		t.Fatalf("history = %v, want the user message as the first entry", got.History)
	}
	none, err := store.GetA2ATask(ctx, db, "no-such")
	if err != nil {
		t.Fatalf("get missing: err = %v, want (nil, nil)", err)
	}
	if none != nil {
		t.Fatalf("get missing = %v, want nil", none)
	}
}

// TestA2ATaskList — newest-first ordering, the three filters, and the
// (statusAt, a2aID) cursor pagination.
func TestA2ATaskList(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/a2alist.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	base := time.Now().UTC().Add(-time.Hour)
	for i, id := range []string{"a2a-a", "a2a-b", "a2a-c"} {
		state := "submitted"
		if i == 1 {
			state = "completed"
		}
		if i == 2 {
			state = "canceled"
		}
		now := base.Add(time.Duration(i) * time.Minute)
		err := store.WriteTx(ctx, db, func(tx *sql.Tx) error {
			return store.CreateA2ATask(ctx, tx, &store.A2ATaskRow{
				A2AID: id, ContextID: "ctx-1", Board: "b",
				TaskKey: "B-" + string(rune('1'+i)), StatusState: state,
				StatusAt: now, UserMessage: `null`, Version: 1, CreatedAt: now,
			})
		})
		if err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	// Newest first: a2a-c, a2a-b, a2a-a. (The first page is requested
	// with a cursor beyond every row — see TestA2ATaskListZeroCursor
	// for why the zero cursor is not usable "from the beginning".)
	future := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	all, err := store.A2ATaskList(ctx, db, store.A2AListFilter{}, 10, future, "")
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if len(all) != 3 || all[0].A2AID != "a2a-c" || all[1].A2AID != "a2a-b" || all[2].A2AID != "a2a-a" {
		t.Fatalf("ordering = %v %v %v, want c b a (status_at desc)", all[0].A2AID, all[1].A2AID, all[2].A2AID)
	}
	// Filter by state.
	done, err := store.A2ATaskList(ctx, db, store.A2AListFilter{State: "completed"}, 10, future, "")
	if err != nil {
		t.Fatalf("list state: %v", err)
	}
	if len(done) != 1 || done[0].A2AID != "a2a-b" {
		t.Fatalf("state filter = %v, want only a2a-b", done)
	}
	// Cursor: after a2a-b's (statusAt, id) → only a2a-a.
	rest, err := store.A2ATaskList(ctx, db, store.A2AListFilter{}, 10, all[1].StatusAt, all[1].A2AID)
	if err != nil {
		t.Fatalf("list cursor: %v", err)
	}
	if len(rest) != 1 || rest[0].A2AID != "a2a-a" {
		t.Fatalf("cursor page = %v, want only a2a-a", rest)
	}
	// Limit.
	page, err := store.A2ATaskList(ctx, db, store.A2AListFilter{}, 2, future, "")
	if err != nil {
		t.Fatalf("list limit: %v", err)
	}
	if len(page) != 2 {
		t.Fatalf("limit page = %d rows, want 2", len(page))
	}
}

// TestA2ATaskListZeroCursor — the zero cursor means "from the beginning":
// the bridge's first page (an empty PageToken leaves cursorStatusAt at the
// zero time) must return rows (LIA-433; this test pinned the defect before
// the fix and flipped to the fixed behavior).
func TestA2ATaskListZeroCursor(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/a2azeroc.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	seedA2ATask(t, db, "a2a-1", "submitted")
	rows, err := store.A2ATaskList(ctx, db, store.A2AListFilter{}, 10, time.Time{}, "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 1 || rows[0].A2AID != "a2a-1" {
		t.Fatalf("zero cursor returned %d rows, want the seeded row from the beginning", len(rows))
	}
}

// TestUpdateA2AStatusState — the OCC law: success bumps the version; a
// moved version is ErrA2AConcurrentModification; a missing row is
// ErrA2ATaskNotFound.
func TestUpdateA2AStatusState(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/a2aocc.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	seedA2ATask(t, db, "a2a-1", "submitted")
	now := time.Now().UTC()

	// Success: version 1 -> 2.
	var v int64
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		var err2 error
		v, err2 = store.UpdateA2AStatusState(ctx, tx, "a2a-1", "working", now, 1)
		return err2
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if v != 2 {
		t.Fatalf("version = %d, want 2", v)
	}
	got, _ := store.GetA2ATask(ctx, db, "a2a-1")
	if got.StatusState != "working" {
		t.Fatalf("state = %q, want working", got.StatusState)
	}

	// Stale version (still 1) → concurrent modification.
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		_, err2 := store.UpdateA2AStatusState(ctx, tx, "a2a-1", "failed", now, 1)
		return err2
	})
	if !errors.Is(err, store.ErrA2AConcurrentModification) {
		t.Fatalf("stale update err = %v, want ErrA2AConcurrentModification", err)
	}
	// Missing row → not found.
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		_, err2 := store.UpdateA2AStatusState(ctx, tx, "no-such", "working", now, 1)
		return err2
	})
	if !errors.Is(err, store.ErrA2ATaskNotFound) {
		t.Fatalf("missing update err = %v, want ErrA2ATaskNotFound", err)
	}
}

// TestAppendA2AHistory — appends with OCC; the history grows; conflict
// and missing are the same law as the status update.
func TestAppendA2AHistory(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/a2ahist.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	seedA2ATask(t, db, "a2a-1", "submitted")

	var v int64
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		var err2 error
		v, err2 = store.AppendA2AHistory(ctx, tx, "a2a-1", `{"role":"agent","parts":[{"text":"ok"}]}`, 1)
		return err2
	})
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if v != 2 {
		t.Fatalf("version = %d, want 2", v)
	}
	got, _ := store.GetA2ATask(ctx, db, "a2a-1")
	if len(got.History) != 2 {
		t.Fatalf("history = %d entries, want 2 (user message + append)", len(got.History))
	}
	// The append is stored as the message object itself (pre-LIA-434 a bound
	// TEXT parameter stored it as a double-encoded JSON string that
	// decodeHistory dropped from List/Get reads).
	var asString string
	if err := json.Unmarshal([]byte(got.History[1]), &asString); err == nil {
		t.Fatalf("appended entry %q is still a JSON string: the double-encoding defect persists", got.History[1])
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(got.History[1]), &m); err != nil {
		t.Fatalf("appended entry %q is not a JSON object: %v", got.History[1], err)
	}
	if m["role"] != "agent" {
		t.Fatalf("appended entry role = %v, want agent", m["role"])
	}
	// Conflict: the version moved.
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		_, err2 := store.AppendA2AHistory(ctx, tx, "a2a-1", `{}`, 1)
		return err2
	})
	if !errors.Is(err, store.ErrA2AConcurrentModification) {
		t.Fatalf("stale append err = %v, want ErrA2A2AConcurrentModification", err)
	}
	// Missing row.
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		_, err2 := store.AppendA2AHistory(ctx, tx, "no-such", `{}`, 1)
		return err2
	})
	if !errors.Is(err, store.ErrA2ATaskNotFound) {
		t.Fatalf("missing append err = %v, want ErrA2ATaskNotFound", err)
	}
}

// TestSetA2ATaskState — the bridge path: overwrites state WITHOUT an OCC
// check and leaves the version untouched; a missing row is an error.
func TestSetA2ATaskState(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/a2astate.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	seedA2ATask(t, db, "a2a-1", "submitted")
	now := time.Now().UTC()

	var v int64
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		var err2 error
		v, err2 = store.SetA2ATaskState(ctx, tx, "a2a-1", "completed", now)
		return err2
	})
	if err != nil {
		t.Fatalf("set state: %v", err)
	}
	if v != 1 {
		t.Fatalf("version = %d, want 1 (the bridge write must not move the OCC token)", v)
	}
	got, _ := store.GetA2ATask(ctx, db, "a2a-1")
	if got.StatusState != "completed" {
		t.Fatalf("state = %q, want completed", got.StatusState)
	}
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		_, err2 := store.SetA2ATaskState(ctx, tx, "no-such", "completed", now)
		return err2
	})
	if !errors.Is(err, store.ErrA2ATaskNotFound) {
		t.Fatalf("missing set err = %v, want ErrA2ATaskNotFound", err)
	}
}

// TestA2ATaskCount — unfiltered and filtered counts.
func TestA2ATaskCount(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/a2acount.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	seedA2ATask(t, db, "a2a-1", "submitted")
	seedA2ATask(t, db, "a2a-2", "completed")
	n, err := store.A2ATaskCount(ctx, db, store.A2AListFilter{})
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Fatalf("count = %d, want 2", n)
	}
	n, err = store.A2ATaskCount(ctx, db, store.A2AListFilter{State: "submitted"})
	if err != nil {
		t.Fatalf("count state: %v", err)
	}
	if n != 1 {
		t.Fatalf("count(state) = %d, want 1", n)
	}
}

// TestFindA2ATaskByBoardKey — the tasks.a2a_id join: a board key with no
// A2A id is (nil, nil); after SetA2AID the join resolves.
func TestFindA2ATaskByBoardKey(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/a2ajoin.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	seedA2ATask(t, db, "a2a-1", "submitted")

	none, err := store.FindA2ATaskByBoardKey(ctx, db, "b", "B-1")
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if none != nil {
		t.Fatalf("find before SetA2AID = %v, want nil", none)
	}
	// Set the join column on the task row. The a2a fixture seeded the
	// task_key as B-1 but no tasks row exists — create one through the
	// engine, then set the column.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO tasks (board, key, title, description, status, priority, assignee, reviewer,
	   labels_json, paths_json, parent_id, claim_expires_at, blocked_status, blocked_reason,
	   attention_reason, attention_since, awaiting_merge_since, last_gate_refusal,
	   created_by, updated_by, a2a_id, version, created_at, updated_at)
		 VALUES ('b', 'B-1', 't', '', 'ready', 1, '', '', '[]', '[]', NULL, NULL, NULL, NULL,
	   NULL, NULL, NULL, NULL, 'op', 'op', NULL, 1, ?, ?)`,
		time.Now().UTC().Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	id, err := taskID(ctx, db, "B-1")
	if err != nil {
		t.Fatalf("task id: %v", err)
	}
	err = store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		return store.SetA2AID(ctx, tx, id, "a2a-1")
	})
	if err != nil {
		t.Fatalf("set a2a id: %v", err)
	}
	got, err := store.FindA2ATaskByBoardKey(ctx, db, "b", "B-1")
	if err != nil {
		t.Fatalf("find after: %v", err)
	}
	if got == nil || got.A2AID != "a2a-1" {
		t.Fatalf("find after SetA2AID = %v, want the a2a-1 row", got)
	}
}
