// SPDX-License-Identifier: AGPL-3.0-only

// backup_test.go — the LIA-252 store pin: a backup taken DURING writes
// (concurrent comment traffic) restores to a database that serves the
// same state (task rows identical, the event log a gapless prefix of the
// source's), and the snapshot prune keeps the newest K and nothing else.
package store_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// seedBackupBoard builds a board with tasks through the engine (the
// write path the backup must capture): four rows, one claimed.
func seedBackupBoard(t *testing.T, db *store.DB) (string, []*store.TaskRow) {
	t.Helper()
	ctx := context.Background()
	core := logic.New(db)
	board, err := core.CreateBoard(ctx, model.BoardSpec{Name: "Backup", Key: "backup", Prefix: "B", Workflow: model.W1Default}, "op")
	if err != nil {
		t.Fatalf("create board: %v", err)
	}
	var tasks []*store.TaskRow
	for _, title := range []string{"T1", "T2", "T3", "T4"} {
		if _, err := core.CreateTask(ctx, board.Key, model.TaskSpec{Title: title, Priority: 2}, "op"); err != nil {
			t.Fatalf("create task %s: %v", title, err)
		}
	}
	tasks, err = store.AllTasks(ctx, db, board.Key)
	if err != nil {
		t.Fatalf("all tasks: %v", err)
	}
	if _, err := core.MoveTask(ctx, board.Key, tasks[0].Key, "ready", "", nil, "op"); err != nil {
		t.Fatalf("move ready: %v", err)
	}
	if _, err := core.ClaimTask(ctx, board.Key, tasks[0].Key, "op"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	return board.Key, tasks
}

// TestBackupParityDuringWrites — the acceptance pin: the backup is taken
// while a writer goroutine drives durable comment traffic; the restored
// database is standalone-openable, serves the same task rows, and its
// event log is a gapless prefix of the source's (the writer may append
// after the backup's instant — those events are not part of the backup).
func TestBackupParityDuringWrites(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src.db")
	db, err := store.Open(src)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	board, tasks := seedBackupBoard(t, db)
	if len(tasks) != 4 {
		t.Fatalf("seed tasks = %d rows, want 4", len(tasks))
	}

	// The writer: durable comment traffic until stopped.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		core := logic.New(db)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := core.AddComment(ctx, board, tasks[1].Key, "tick", "", "op"); err != nil {
				t.Errorf("writer: %v", err)
				return
			}
		}
	}()

	dst := filepath.Join(tmp, "backup.db")
	if err := store.Backup(ctx, db, dst); err != nil {
		t.Fatalf("backup: %v", err)
	}
	close(stop)
	wg.Wait()
	if err := db.Close(); err != nil {
		t.Fatalf("close src: %v", err)
	}

	// Restore = open the backup file standalone (the I5 law at the
	// store level): it must serve the same state.
	dbB, err := store.Open(dst)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer dbB.Close()
	srcDB, err := store.Open(src)
	if err != nil {
		t.Fatalf("reopen src: %v", err)
	}
	defer srcDB.Close()

	// Task rows: identical (the writer touched only comments).
	tasksA, err := store.AllTasks(ctx, srcDB, board)
	if err != nil {
		t.Fatalf("src tasks: %v", err)
	}
	tasksB, err := store.AllTasks(ctx, dbB, board)
	if err != nil {
		t.Fatalf("backup tasks: %v", err)
	}
	if len(tasksB) != len(tasksA) {
		t.Fatalf("backup tasks = %d rows, want %d", len(tasksB), len(tasksA))
	}
	for i := range tasksA {
		if tasksB[i].Key != tasksA[i].Key || tasksB[i].Status != tasksA[i].Status ||
			tasksB[i].Assignee != tasksA[i].Assignee || tasksB[i].Version != tasksA[i].Version {
			t.Fatalf("task[%d] = %+v, want %+v", i, tasksB[i], tasksA[i])
		}
	}

	// Event log: the restored log is a gapless prefix of the source's.
	const big = 100000
	evsA, err := store.ListEvents(ctx, srcDB, board, 0, big)
	if err != nil {
		t.Fatalf("src events: %v", err)
	}
	evsB, err := store.ListEvents(ctx, dbB, board, 0, big)
	if err != nil {
		t.Fatalf("backup events: %v", err)
	}
	if len(evsB) > len(evsA) {
		t.Fatalf("backup log longer than source: %d > %d", len(evsB), len(evsA))
	}
	if len(evsB) == 0 {
		t.Fatal("backup log is empty: the seed events must have been captured")
	}
	bySeq := map[int64]*store.Event{}
	for _, e := range evsA {
		bySeq[e.Seq] = e
	}
	for _, e := range evsB {
		want, ok := bySeq[e.Seq]
		if !ok {
			t.Fatalf("restored event seq %d not in the source log", e.Seq)
		}
		wantKey := ""
		if want.TaskKey != nil {
			wantKey = *want.TaskKey
		}
		gotKey := ""
		if e.TaskKey != nil {
			gotKey = *e.TaskKey
		}
		if want.Kind != e.Kind || want.Actor != e.Actor || wantKey != gotKey {
			t.Fatalf("restored event seq %d = (%s, %s, %s), want (%s, %s, %s)",
				e.Seq, e.Kind, e.Actor, gotKey, want.Kind, want.Actor, wantKey)
		}
	}
	// Gapless: the restored log's seqs are exactly 1..N.
	for i, e := range evsB {
		if e.Seq != int64(i+1) {
			t.Fatalf("restored log gap at index %d: seq %d", i, e.Seq)
		}
	}
}

// TestBackupRefusesExisting — the footgun guard: a second backup must not
// silently overwrite an existing destination (VACUUM INTO's behavior over
// an existing file is the pinned one).
func TestBackupRefusesExisting(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src.db")
	db, err := store.Open(src)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	dst := filepath.Join(tmp, "backup.db")
	if err := store.Backup(ctx, db, dst); err != nil {
		t.Fatalf("first backup: %v", err)
	}
	if err := store.Backup(ctx, db, dst); err == nil {
		t.Fatal("second backup over an existing file: want an error")
	}
}

// TestPruneSnapshots — the retention law: the newest K survive, the
// older are removed (oldest first in the report), foreign files are
// never touched, and keep >= all prunes nothing.
func TestPruneSnapshots(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"liaisely-20260101T000000Z.db",
		"liaisely-20260102T000000Z.db",
		"notes.txt", // foreign: never touched
		"liaisely-20260103T000000Z.db",
		"liaisely-20260104T000000Z.db",
		"liaisely-20260105T000000Z.db",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := store.PruneSnapshots(dir, 2)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	want := []string{
		"liaisely-20260101T000000Z.db",
		"liaisely-20260102T000000Z.db",
		"liaisely-20260103T000000Z.db",
	}
	if len(removed) != len(want) {
		t.Fatalf("removed = %v, want %v", removed, want)
	}
	for i := range want {
		if removed[i] != want[i] {
			t.Fatalf("removed[%d] = %s, want %s (all: %v)", i, removed[i], want[i], removed)
		}
	}
	for _, n := range []string{"liaisely-20260104T000000Z.db", "liaisely-20260105T000000Z.db", "notes.txt"} {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Fatalf("prune removed a survivor: %s: %v", n, err)
		}
	}
	// keep >= all: nothing removed.
	removed, err = store.PruneSnapshots(dir, 10)
	if err != nil || len(removed) != 0 {
		t.Fatalf("prune keep=10: removed %v (err %v), want none", removed, err)
	}
	// keep <= 0: nothing removed.
	removed, err = store.PruneSnapshots(dir, 0)
	if err != nil || len(removed) != 0 {
		t.Fatalf("prune keep=0: removed %v (err %v), want none", removed, err)
	}
}
