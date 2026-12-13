// SPDX-License-Identifier: AGPL-3.0-only

// retention_test.go — the D4 server-job gate (plan M7 §4.5/§5): the
// retention compaction job behind --retention, over the REAL server
// (Run, real listen, real goroutine) with a fake clock (the api.Config
// test hook, plan §19):
//
//   - the job's window arithmetic: events INSIDE the window at t0 stay
//     hot across several ticks; only after the clock advances +31 days
//     (window 30d) does a tick archive them
//   - the move is real: the hot table loses the rows, an archive file
//     appears next to the DB, and the archive-aware replay check
//     (hot ∪ archives == 1..max, no overlap) still passes
//   - idempotency: the next ticks archive nothing new
//   - --retention 0d: zero behavior change — no job, no files, hot
//     rows untouched, even on events that would be eligible
package api_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/retention"
	"github.com/Greg-GB/liaisely/internal/store"
)

// advClock is the advancing fake clock for the job test (the
// api.Config test hook, plan §19).
type advClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *advClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *advClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// archiveCount counts the archive files (gz only) next to a db file.
func archiveCount(t *testing.T, dbPath string) int {
	t.Helper()
	ents, err := os.ReadDir(filepath.Dir(dbPath))
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	n := 0
	base := filepath.Base(dbPath) + ".archive-"
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), base) && strings.HasSuffix(e.Name(), ".jsonl.gz") {
			n++
		}
	}
	return n
}

// waitForArchiveCount polls until the db has the wanted archive-file count.
func waitForArchiveCount(t *testing.T, dbPath string, n int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if archiveCount(t, dbPath) == n {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d archive file(s), have %d", n, archiveCount(t, dbPath))
}

// startRetentionServer runs a REAL server (Run: listen + background
// jobs) on a fresh DB with the retention job configured, and returns the
// db path and a cleanup that stops it.
func startRetentionServer(t *testing.T, clock *advClock, retentionDur time.Duration) string {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ret.db")
	srv, err := api.New(api.Config{
		Database:       dbPath,
		Listen:         "127.0.0.1:0",
		Token:          "ret-test-token",
		Version:        "ret",
		Agent:          "ret",
		Clock:          clock,
		Retention:      retentionDur,
		RetentionEvery: 150 * time.Millisecond,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return dbPath
}

// seedClosedTask opens a SECOND connection on the same file and writes a
// closed task whose events are backdated to `at` (the backdating seam:
// AppendEvent takes `now` from its caller).
func seedClosedTask(t *testing.T, dbPath, board string, at time.Time) {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open second connection: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	wf, err := json.Marshal(model.W1Default)
	if err != nil {
		t.Fatalf("marshal workflow: %v", err)
	}
	if err := store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		_, err := store.CreateBoard(ctx, tx, board, "Retention "+board, "RET", string(wf), 0, 0, false, 0, 0, at)
		return err
	}); err != nil {
		t.Fatalf("create board: %v", err)
	}
	var id int64
	if err := store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		var e error
		id, e = store.CreateTask(ctx, tx, &store.TaskRow{
			Board: board, Key: board + "-1", Title: "old closed task",
			Status: "done", Priority: 2, CreatedBy: "setup", UpdatedBy: "setup",
			CreatedAt: at, UpdatedAt: at,
		}, nil)
		return e
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	for i, kind := range []string{"task_created", "move"} {
		ts := at.Add(time.Duration(i) * time.Hour)
		if err := store.WriteTx(ctx, db, func(tx *sql.Tx) error {
			_, e := store.AppendEvent(ctx, tx, board, &id, kind, "setup", "{}", ts)
			return e
		}); err != nil {
			t.Fatalf("append event: %v", err)
		}
	}
}

// hotCount returns the hot event rows for a board (second connection).
func hotCount(t *testing.T, dbPath, board string) int {
	t.Helper()
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	n, err := store.HotBoardCounts(context.Background(), db, board)
	if err != nil {
		t.Fatalf("hot counts: %v", err)
	}
	return n[board]
}

// TestRetentionJob — the nightly job over the real server with a fake
// clock: inside the window at t0 the events stay hot across ticks; after
// the clock advances +31 days a tick archives them; later ticks are
// idempotent; replay stays gapless across the boundary.
func TestRetentionJob(t *testing.T) {
	t0 := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	clock := &advClock{now: t0}
	dbPath := startRetentionServer(t, clock, 30*24*time.Hour)

	// Closed task, events 10 days before t0 — INSIDE the 30d window at
	// t0 (not yet eligible; this is what the fake clock proves).
	seedClosedTask(t, dbPath, "ret", t0.Add(-10*24*time.Hour))

	// Several ticks at t0: nothing may be archived.
	time.Sleep(500 * time.Millisecond)
	if n := archiveCount(t, dbPath); n != 0 {
		t.Fatalf("inside the window: %d archive file(s), want 0", n)
	}
	if n := hotCount(t, dbPath, "ret"); n != 2 {
		t.Fatalf("inside the window: hot rows = %d, want 2", n)
	}

	// Advance the clock +31 days: the events are now past the window.
	// The next job tick must archive them.
	clock.set(t0.Add(31 * 24 * time.Hour))
	waitForArchiveCount(t, dbPath, 1, 10*time.Second)
	if n := hotCount(t, dbPath, "ret"); n != 0 {
		t.Fatalf("after the pass: hot rows = %d, want 0 (both rows archived)", n)
	}

	// Replay across the boundary still holds: 1..3, no overlap, tail
	// intact. The hot row the verify sees is the compaction audit marker
	// (LIA-260): a global (board "") row, so it does not show up in the
	// per-board hot count above but does in the global totals.
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	v, err := retention.Verify(context.Background(), db, "ret")
	if err != nil {
		t.Fatalf("verify after the server job: %v", err)
	}
	if v.Max != 3 || v.Hot != 1 || v.Archived != 2 || v.Archives != 1 {
		t.Fatalf("verify after the job = max %d, hot %d + archived %d across %d, want 3, 1 + 2 across 1", v.Max, v.Hot, v.Archived, v.Archives)
	}

	// Idempotency: further ticks archive nothing new.
	time.Sleep(500 * time.Millisecond)
	if n := archiveCount(t, dbPath); n != 1 {
		t.Fatalf("idempotency: archive files = %d, want still 1", n)
	}
}

// TestRetentionZeroIsNoop — --retention 0d: the job never starts (zero
// behavior change): even events that would be eligible stay hot and no
// archive file is ever written.
func TestRetentionZeroIsNoop(t *testing.T) {
	t0 := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	clock := &advClock{now: t0}
	dbPath := startRetentionServer(t, clock, 0)

	// Eligible-looking events (40 days old, closed task) — but the job
	// does not run at all when retention is 0.
	seedClosedTask(t, dbPath, "ret", t0.Add(-40*24*time.Hour))
	clock.set(t0.Add(31 * 24 * time.Hour))

	time.Sleep(600 * time.Millisecond)
	if n := archiveCount(t, dbPath); n != 0 {
		t.Fatalf("retention=0 must never write archives, found %d", n)
	}
	if n := hotCount(t, dbPath, "ret"); n != 2 {
		t.Fatalf("retention=0 must leave the hot table untouched: rows = %d, want 2", n)
	}
}
