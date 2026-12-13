// SPDX-License-Identifier: AGPL-3.0-only

// notes_test.go — the note entity's store layer (schema v39, LIA-748,
// docs/engine-features.md): the row shape the engine law rides on. The
// engine owns the law (provenance, append-only, one per done task);
// these tests pin the store's shape: the key space (NT-<id>, the notes
// sequence — its own numbering, never reused), the UNIQUE
// board+task_key backstop, the list order (id order = creation order,
// newest last) with the list idiom's page law, the board scope (notes
// never cross boards), and the two windowed reads the note and the
// briefing use (NotesSince, the candidate pool; EventsForTaskAsc, the
// timeline's oldest-first slice).
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func openNotesTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "notes.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	mustBoard(t, db, "t")
	return db
}

// note inserts a note through the real write path (NextNoteID +
// CreateNoteTx, the engine's own construction) and fails the test on
// error.
func note(t *testing.T, db *DB, board, taskKey, title, body string, at time.Time) *NoteRow {
	t.Helper()
	row := &NoteRow{
		Board:     board,
		TaskKey:   taskKey,
		Title:     title,
		Body:      body,
		Sha:       Sha256Hex([]byte(body)),
		CreatedBy: "board",
		CreatedAt: at,
	}
	err := WriteTx(context.Background(), db, func(tx *sql.Tx) error {
		id, err := NextNoteID(context.Background(), tx)
		if err != nil {
			return err
		}
		row.Key = "NT-" + strconv.FormatInt(id, 10)
		row.ID, err = CreateNoteTx(context.Background(), tx, row)
		return err
	})
	if err != nil {
		t.Fatalf("insert note %s: %v", taskKey, err)
	}
	return row
}

// The key space: NT-<id> from the notes sequence (its own numbering,
// distinct from the task key space), one per insert, never reused.
func TestNoteKeySpace(t *testing.T) {
	db := openNotesTestDB(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	n1 := note(t, db, "t", "T-1", "one", "body one", now)
	n2 := note(t, db, "t", "T-2", "two", "body two", now)
	if n1.Key != "NT-1" || n2.Key != "NT-2" {
		t.Fatalf("keys = %s, %s, want NT-1, NT-2", n1.Key, n2.Key)
	}
	// The sequence is its own: the board's task prefix is T, the notes'
	// numbering is NT — the two key spaces never collide.
	if n1.ID != 1 || n2.ID != 2 {
		t.Fatalf("ids = %d, %d, want 1, 2", n1.ID, n2.ID)
	}
	// The (board, key) point read, and the (board, task_key) point read.
	got, err := GetNoteByBoardKey(context.Background(), db, "t", "NT-1")
	if err != nil || got == nil || got.TaskKey != "T-1" {
		t.Fatalf("get by key: %+v, %v", got, err)
	}
	got, err = GetNoteByTaskKey(context.Background(), db, "t", "T-2")
	if err != nil || got == nil || got.Key != "NT-2" {
		t.Fatalf("get by task: %+v, %v", got, err)
	}
	// Absent: (nil, nil) — no error (the read side maps it to 404).
	absent, err := GetNoteByBoardKey(context.Background(), db, "t", "NT-99")
	if err != nil || absent != nil {
		t.Fatalf("absent by key: %+v, %v", absent, err)
	}
	absent, err = GetNoteByTaskKey(context.Background(), db, "t", "T-99")
	if err != nil || absent != nil {
		t.Fatalf("absent by task: %+v, %v", absent, err)
	}
}

// The UNIQUE board+task_key backstop: a second note for the same task
// is a write-time refusal (the one-note-per-done-task law's store half
// — done is terminal-final, so the engine never tries it; the
// constraint is what makes "never" structural).
func TestNoteUniqueTaskBackstop(t *testing.T) {
	db := openNotesTestDB(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	note(t, db, "t", "T-1", "one", "body one", now)
	err := WriteTx(context.Background(), db, func(tx *sql.Tx) error {
		id, err := NextNoteID(context.Background(), tx)
		if err != nil {
			return err
		}
		_, err = CreateNoteTx(context.Background(), tx, &NoteRow{
			Board: "t", Key: "NT-" + strconv.FormatInt(id, 10), TaskKey: "T-1",
			Title: "dup", Body: "body dup", Sha: Sha256Hex([]byte("body dup")),
			CreatedBy: "board", CreatedAt: now,
		})
		return err
	})
	if err == nil {
		t.Fatal("duplicate (board, task_key): expected a write-time refusal")
	}
}

// The same task key on a DIFFERENT board is a distinct note (the
// constraint is board-scoped: the key space is per-board).
func TestNoteBoardScope(t *testing.T) {
	db := openNotesTestDB(t)
	mustBoard(t, db, "u")
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	note(t, db, "t", "T-1", "on t", "body t", now)
	note(t, db, "u", "T-1", "on u", "body u", now)
	// Board t sees only its own note; board u's is its own NT-1 in its
	// own sequence.
	page, next, err := ListNotes(context.Background(), db, "t", 0, 0)
	if err != nil || len(page) != 1 || next != 0 {
		t.Fatalf("board t page: %d notes, next %d, %v", len(page), next, err)
	}
	if page[0].Board != "t" || page[0].Title != "on t" {
		t.Fatalf("board t note = %+v, want the t note", page[0])
	}
	page, _, err = ListNotes(context.Background(), db, "u", 0, 0)
	if err != nil || len(page) != 1 || page[0].Title != "on u" {
		t.Fatalf("board u page: %d notes, %v", len(page), err)
	}
}

// The list: id order (creation order), newest last, with the list
// idiom's page law (a full page with rows past it carries a next
// offset; the last partial page carries none) and the board scope.
func TestNoteListOrder(t *testing.T) {
	db := openNotesTestDB(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for i, k := range []string{"T-1", "T-2", "T-3"} {
		note(t, db, "t", k, "title "+k, "body "+k, now.Add(time.Duration(i)*time.Hour))
	}
	page, next, err := ListNotes(context.Background(), db, "t", 0, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page) != 3 || next != 0 {
		t.Fatalf("page = %d notes, next %d, want 3 / 0", len(page), next)
	}
	want := []string{"NT-1", "NT-2", "NT-3"}
	for i, n := range page {
		if n.Key != want[i] {
			t.Fatalf("order = %s, want %s", n.Key, want[i])
		}
	}
	// limit 2 → two notes + a next offset; the tail page → one note,
	// no next.
	page, next, err = ListNotes(context.Background(), db, "t", 2, 0)
	if err != nil || len(page) != 2 || next != 2 {
		t.Fatalf("limit 2: %d notes, next %d, %v", len(page), next, err)
	}
	page, next, err = ListNotes(context.Background(), db, "t", 2, 2)
	if err != nil || len(page) != 1 || next != 0 {
		t.Fatalf("cursor 2: %d notes, next %d, %v", len(page), next, err)
	}
}

// NotesSince: the briefing's candidate pool read — notes created at or
// after the cut, in id order (the boundary is inclusive).
func TestNotesSince(t *testing.T) {
	db := openNotesTestDB(t)
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 1, 1, 15, 0, 0, 0, time.UTC)
	note(t, db, "t", "T-1", "old", "body old", t0)
	note(t, db, "t", "T-2", "new", "body new", t1)
	// The cut at the older note's instant: inclusive → both.
	rows, err := NotesSince(context.Background(), db, "t", t0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("since t0: %d rows, %v", len(rows), err)
	}
	// The cut between the two: only the newer.
	rows, err = NotesSince(context.Background(), db, "t", t0.Add(time.Hour))
	if err != nil || len(rows) != 1 || rows[0].Key != "NT-2" {
		t.Fatalf("since t0+1h: %d rows, %v", len(rows), err)
	}
	// The cut past everything: empty.
	rows, err = NotesSince(context.Background(), db, "t", t1.Add(time.Hour))
	if err != nil || len(rows) != 0 {
		t.Fatalf("since t1+1h: %d rows, %v", len(rows), err)
	}
}

// AllNotes: the board's whole notes sequence in id order.
func TestAllNotes(t *testing.T) {
	db := openNotesTestDB(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	note(t, db, "t", "T-1", "one", "body one", now)
	note(t, db, "t", "T-2", "two", "body two", now)
	rows, err := AllNotes(context.Background(), db, "t")
	if err != nil || len(rows) != 2 {
		t.Fatalf("all: %d rows, %v", len(rows), err)
	}
	if rows[0].Key != "NT-1" || rows[1].Key != "NT-2" {
		t.Fatalf("order = %s, %s, want NT-1, NT-2", rows[0].Key, rows[1].Key)
	}
}

// EventsForTaskAsc: the note's timeline read — the task's events
// oldest-first (seq order), capped at the window. The desc twin
// (EventsForTask) keeps its newest-first order; the two windows read
// the same log in opposite directions.
func TestEventsForTaskAsc(t *testing.T) {
	db := openNotesTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	// A task row to hang the events on (the v38-test idiom: the
	// minimum column set).
	if _, err := db.ExecContext(ctx,
		`INSERT INTO tasks (board, key, title, status, created_by, updated_by, created_at, updated_at)
		 VALUES ('t', 'T-9', 'asc target', 'ready', 'a', 'a', ?, ?)`,
		nowText(now), nowText(now)); err != nil {
		t.Fatalf("insert task: %v", err)
	}
	var taskID int64
	if err := db.QueryRowContext(ctx,
		`SELECT id FROM tasks WHERE board = 't' AND key = 'T-9'`).Scan(&taskID); err != nil {
		t.Fatalf("task id: %v", err)
	}
	// Insert out of seq order: the read must still come back ascending.
	for _, seq := range []int64{2, 3, 1} {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO events (seq, board, task_id, kind, actor, data_json, at)
			 VALUES (?, 't', ?, ?, 'a', '{}', ?)`, seq, taskID, "task-moved", nowText(now)); err != nil {
			t.Fatalf("insert event %d: %v", seq, err)
		}
	}
	evs, err := EventsForTaskAsc(ctx, db, taskID, 10)
	if err != nil {
		t.Fatalf("asc: %v", err)
	}
	if len(evs) != 3 || evs[0].Seq != 1 || evs[1].Seq != 2 || evs[2].Seq != 3 {
		t.Fatalf("asc order = %v, want 1, 2, 3", seqs(evs))
	}
	// The cap keeps the OLDEST (the timeline's first-active walk
	// starts at the head of the log).
	evs, err = EventsForTaskAsc(ctx, db, taskID, 2)
	if err != nil || len(evs) != 2 || evs[0].Seq != 1 || evs[1].Seq != 2 {
		t.Fatalf("asc cap 2 = %v, want 1, 2", seqs(evs))
	}
	// The desc twin keeps its own law (newest first).
	evs, err = EventsForTask(ctx, db, taskID, 2)
	if err != nil || len(evs) != 2 || evs[0].Seq != 3 || evs[1].Seq != 2 {
		t.Fatalf("desc cap 2 = %v, want 3, 2", seqs(evs))
	}
	// The task key resolves onto the event (the reader's convenience).
	if evs[0].TaskKey == nil || *evs[0].TaskKey != "T-9" {
		t.Fatalf("task key = %v, want T-9", evs[0].TaskKey)
	}
}

func seqs(evs []*Event) []int64 {
	out := make([]int64, 0, len(evs))
	for _, e := range evs {
		out = append(out, e.Seq)
	}
	return out
}
