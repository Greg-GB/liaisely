// SPDX-License-Identifier: AGPL-3.0-only

// attention_test.go — the attention mark's store surface (M11, LIA-120,
// docs/llm-surfaces.md §4b): SetAttention's write/clear round-trip
// (version bump + the "board" attribution), CountAttention's board scope,
// and LastEventAtForTask's silence clock — including the exclusion of the
// sweep's own mark events (a mark is a consequence of the silence, not
// activity that resolves it).
package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"

	_ "modernc.org/sqlite"
)

type attEnv struct {
	db  *store.DB
	ctx context.Context
	t0  time.Time
}

func newAttEnv(t *testing.T) *attEnv {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "att.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	e := &attEnv{db: db, ctx: context.Background(), t0: time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)}
	wf, err := json.Marshal(model.W1Default)
	if err != nil {
		t.Fatalf("marshal workflow: %v", err)
	}
	if err := store.WriteTx(e.ctx, db, func(tx *sql.Tx) error {
		_, e := store.CreateBoard(e.ctx, tx, "att", "Attention", "ATT", string(wf), 0, 0, false, 0, 0, e.t0)
		return e
	}); err != nil {
		t.Fatalf("create board: %v", err)
	}
	return e
}

// addTask creates a row (status via mutate) and returns its id + key.
func (e *attEnv) addTask(t *testing.T, key, status string) int64 {
	t.Helper()
	var id int64
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		var err error
		id, err = store.CreateTask(e.ctx, tx, &store.TaskRow{
			Board: "att", Key: key, Title: key,
			Status: status, Priority: 2, CreatedBy: "setup", UpdatedBy: "setup",
			CreatedAt: e.t0, UpdatedAt: e.t0,
		}, nil)
		return err
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	return id
}

func (e *attEnv) setAttention(t *testing.T, id int64, reason, since *string) {
	t.Helper()
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		return store.SetAttention(e.ctx, tx, id, reason, since)
	}); err != nil {
		t.Fatalf("set attention: %v", err)
	}
}

// TestSetAttentionRoundtrip — the mark round-trips through the row scan
// and sets and clears as the sweep does it. The mark is board metadata,
// not a row change: it writes no version, no updated_at, no updated_by
// (the R3 flicker fix — a mark's own write must not invalidate the mark's
// own clock; the row-state clock is stamped only by real row changes), so
// a standing mark persists tick over tick (marked exactly once) and the
// optimistic-concurrency version is untouched by the sweep's bookkeeping.
func TestSetAttentionRoundtrip(t *testing.T) {
	e := newAttEnv(t)
	id := e.addTask(t, "att-1", "blocked")

	mark := "blocked-stale: no row events since 2026-09-01T12:00:00Z (>=12h)"
	sinceStr := "2026-09-02T00:01:00Z"
	sinceT, _ := time.Parse(time.RFC3339, sinceStr)
	e.setAttention(t, id, &mark, &sinceStr)

	row, err := store.GetTaskByBoardKey(e.ctx, e.db, "att", "att-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if row.AttentionReason == nil || *row.AttentionReason != mark {
		t.Fatalf("attention_reason = %v, want %q", row.AttentionReason, mark)
	}
	if row.AttentionSince == nil || !row.AttentionSince.Equal(sinceT) {
		t.Fatalf("attention_since = %v, want %v", row.AttentionSince, sinceT)
	}
	if row.Version != 1 {
		t.Fatalf("version = %d, want 1 (the mark is metadata: no version bump)", row.Version)
	}
	if row.UpdatedBy != "setup" {
		t.Fatalf("updated_by = %q, want the last real change's actor (\"setup\") — the mark write is not a row change", row.UpdatedBy)
	}
	if !row.UpdatedAt.Equal(e.t0) {
		t.Fatalf("updated_at = %v, want the row state clock untouched (%v) — a mark's write must not stamp it", row.UpdatedAt, e.t0)
	}

	// The clear: nil reason wipes both columns. The version stays put.
	e.setAttention(t, id, nil, nil)
	row, err = store.GetTaskByBoardKey(e.ctx, e.db, "att", "att-1")
	if err != nil {
		t.Fatalf("get task after clear: %v", err)
	}
	if row.AttentionReason != nil || row.AttentionSince != nil {
		t.Fatalf("clear left a mark: %+v", row.AttentionReason)
	}
	if row.Version != 1 {
		t.Fatalf("version = %d, want 1 (the clear is metadata too)", row.Version)
	}
}

// TestCountAttention — the board-scoped count of marked rows: zero when
// unmarked, exact as marks are set and cleared, and blind to other boards.
func TestCountAttention(t *testing.T) {
	e := newAttEnv(t)
	if n, err := store.CountAttention(e.ctx, e.db, "att"); err != nil || n != 0 {
		t.Fatalf("initial count = %d (%v), want 0", n, err)
	}
	i1 := e.addTask(t, "att-1", "blocked")
	i2 := e.addTask(t, "att-2", "in_progress")
	mark := "blocked-stale: x"
	e.setAttention(t, i1, &mark, nil)
	if n, _ := store.CountAttention(e.ctx, e.db, "att"); n != 1 {
		t.Fatalf("count = %d, want 1", n)
	}
	e.setAttention(t, i2, &mark, nil)
	if n, _ := store.CountAttention(e.ctx, e.db, "att"); n != 2 {
		t.Fatalf("count = %d, want 2", n)
	}
	e.setAttention(t, i1, nil, nil)
	if n, _ := store.CountAttention(e.ctx, e.db, "att"); n != 1 {
		t.Fatalf("count after clear = %d, want 1", n)
	}

	// A mark on another board does not count here.
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		_, e := store.CreateBoard(e.ctx, tx, "att2", "Attention two", "ATT", `{"statuses":[{"key":"ready","role":"ready"}]}`, 0, 0, false, 0, 0, e.t0)
		return e
	}); err != nil {
		t.Fatalf("create second board: %v", err)
	}
	var j int64
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		var err error
		j, err = store.CreateTask(e.ctx, tx, &store.TaskRow{
			Board: "att2", Key: "ATT-1", Title: "other board",
			Status: "ready", Priority: 2, CreatedBy: "setup", UpdatedBy: "setup",
			CreatedAt: e.t0, UpdatedAt: e.t0,
		}, nil)
		return err
	}); err != nil {
		t.Fatalf("create task on second board: %v", err)
	}
	e.setAttention(t, j, &mark, nil)
	if n, _ := store.CountAttention(e.ctx, e.db, "att"); n != 1 {
		t.Fatalf("cross-board leak: count = %d, want 1", n)
	}
	if n, _ := store.CountAttention(e.ctx, e.db, "att2"); n != 1 {
		t.Fatalf("second board count = %d, want 1", n)
	}
}

// TestLastEventAtForTask — the silence clock: the newest row-scoped event
// of ANY kind, nil when the row has no events (compacted log), and the
// sweep's own mark events excluded — otherwise the sweep would oscillate
// (mark → its own event clears it → mark).
func TestLastEventAtForTask(t *testing.T) {
	e := newAttEnv(t)
	markEvent := `{"fields":{"attention_reason":"blocked-stale: x"}}`

	// No events at all: nil.
	i0 := e.addTask(t, "att-0", "blocked")
	if at, err := store.LastEventAtForTask(e.ctx, e.db, i0); err != nil || at != nil {
		t.Fatalf("empty row: at=%v err=%v, want nil", at, err)
	}

	// Two ordinary events: the newest wins.
	i1 := e.addTask(t, "att-1", "blocked")
	evAt := e.t0.Add(time.Hour)
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		_, e := store.AppendEvent(e.ctx, tx, "att", &i1, "task_created", "setup", "{}", e.t0)
		return e
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		_, e := store.AppendEvent(e.ctx, tx, "att", &i1, "commented", "agent", `{"body":"still on it"}`, evAt)
		return e
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if at, err := store.LastEventAtForTask(e.ctx, e.db, i1); err != nil || at == nil || !at.Equal(evAt) {
		t.Fatalf("newest event: at=%v err=%v, want %v", at, err, evAt)
	}

	// A NEWER mark event does not advance the clock (the exclusion).
	late := e.t0.Add(2 * time.Hour)
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		_, e := store.AppendEvent(e.ctx, tx, "att", &i1, "task-patched", "board", markEvent, late)
		return e
	}); err != nil {
		t.Fatalf("append mark event: %v", err)
	}
	if at, err := store.LastEventAtForTask(e.ctx, e.db, i1); err != nil || at == nil || !at.Equal(evAt) {
		t.Fatalf("mark event must not count: at=%v err=%v, want %v", at, err, evAt)
	}

	// A row whose ONLY event is a mark event: nil (the silence stands).
	i2 := e.addTask(t, "att-2", "blocked")
	if err := store.WriteTx(e.ctx, e.db, func(tx *sql.Tx) error {
		_, e := store.AppendEvent(e.ctx, tx, "att", &i2, "task-patched", "board", markEvent, late)
		return e
	}); err != nil {
		t.Fatalf("append mark event: %v", err)
	}
	if at, err := store.LastEventAtForTask(e.ctx, e.db, i2); err != nil || at != nil {
		t.Fatalf("mark-only row: at=%v err=%v, want nil", at, err)
	}
}
