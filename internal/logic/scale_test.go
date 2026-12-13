// SPDX-License-Identifier: AGPL-3.0-only

// scale_test.go — LIA-426: the single-host scale ceiling, measured on
// the engine directly (no API face). The workloads:
//
//   - BenchmarkMoves: move load on a long-lived row — claim, move to
//     review, reject (back to in_progress), release (back to ready) —
//     every write pinned to the version the previous write returned
//     (the optimistic-concurrency path), plus the event-log growth
//     (bytes per event and the log's row count at the end).
//   - BenchmarkTaskAdds: raw task-add rate on one board.
//   - BenchmarkListTasksReady: read load — a status-filtered list over
//     a 10k-task board.
//   - BenchmarkAttentionView: read load — the attention view over a
//     board with 1000 rows in review (one pending decision each).
//
// The bench boards carry an explicit 64 MiB input cap so the LIA-318
// free-text bound cannot mask the DB ceiling (it is a separate,
// already-shipped bound). Benchmarks only: the standing test suite
// does not run them (`go test` without -bench is untouched).
//
// Reproduce: go test -run XXX -bench . -benchtime 1x ./internal/logic/
package logic

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// newScaleEnv builds an isolated engine over a fresh temp DB with one
// bench board (explicit 64 MiB input cap). Returns the env and the DB
// file path (for the log-growth measurement).
func newScaleEnv(t testing.TB, capBytes int64) (*env, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scale.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("open scale db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	core := New(db)
	core.SetVersion("bench")
	clock := &fakeClock{now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	core.SetClock(clock)

	e := &env{core: core, clock: clock, board: "s"}
	if _, err := core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: e.board, Name: e.board, Prefix: "S",
		Workflow: model.W1Default,
		InputCap: capBytes,
	}, "bench"); err != nil {
		t.Fatalf("create bench board: %v", err)
	}
	return e, path
}

// mustMove drives one claim -> review -> reject -> release cycle on the
// row, pinning each write to the version the previous one returned.
// The reject is played by the reviewer (the review law: the reviewer
// alone may reject); the row's reviewer is seeded as "rev", distinct
// from the assignee "bench" (self-review refusal).
func (e *env) mustMoveCycle(t testing.TB, key string) {
	t.Helper()
	res, err := e.core.ClaimTask(e.ctx(), e.board, key, "bench")
	if err != nil {
		t.Fatalf("claim %s: %v", key, err)
	}
	task := res.Task
	ver := &task.Version
	task, err = e.core.MoveTask(e.ctx(), e.board, key, "review", "bench", ver, "bench")
	if err != nil {
		t.Fatalf("move %s to review: %v", key, err)
	}
	ver = &task.Version
	task, err = e.core.Reject(e.ctx(), e.board, key, "bench", ver, "rev")
	if err != nil {
		t.Fatalf("reject %s: %v", key, err)
	}
	ver = &task.Version
	task, err = e.core.Release(e.ctx(), e.board, key, "bench", ver, "bench")
	if err != nil {
		t.Fatalf("release %s: %v", key, err)
	}
}

// seedReady creates n tasks (optionally with a reviewer) and moves each
// to ready (W1Default starts new rows in backlog; claimable from ready
// only).
func (e *env) seedReady(t testing.TB, n int, reviewer string) {
	t.Helper()
	for i := 0; i < n; i++ {
		task, err := e.core.CreateTask(e.ctx(), e.board,
			model.TaskSpec{Title: fmt.Sprintf("task %d", i), Reviewer: reviewer}, "bench")
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
		if _, err := e.core.MoveTask(e.ctx(), e.board, task.Key, "ready", "bench", nil, "bench"); err != nil {
			t.Fatalf("ready %d: %v", i, err)
		}
	}
}

// BenchmarkMoves — the move load on a long-lived row (four engine
// writes per iteration, version-pinned). Reports the event-log growth:
// bytes per event and the log's row count after the run.
func BenchmarkMoves(b *testing.B) {
	e, path := newScaleEnv(b, 64<<20)
	task, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{Title: "bench row", Reviewer: "rev"}, "bench")
	if err != nil {
		b.Fatalf("create bench row: %v", err)
	}
	if _, err := e.core.MoveTask(e.ctx(), e.board, task.Key, "ready", "bench", nil, "bench"); err != nil {
		b.Fatalf("ready bench row: %v", err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.mustMoveCycle(b, task.Key)
	}
	b.StopTimer()
	var events int64
	if err := e.core.DB().QueryRow("SELECT count(*) FROM events").Scan(&events); err != nil {
		b.Fatalf("count events: %v", err)
	}
	if fi, err := os.Stat(path); err == nil {
		b.ReportMetric(float64(fi.Size())/float64(events), "B/event")
	}
	b.ReportMetric(float64(events)/float64(b.N), "events/cycle")
}

// BenchmarkTaskAdds — raw task-add rate on one board.
func BenchmarkTaskAdds(b *testing.B) {
	e, _ := newScaleEnv(b, 64<<20)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := e.core.CreateTask(e.ctx(), e.board,
			model.TaskSpec{Title: fmt.Sprintf("task %d", i)}, "bench"); err != nil {
			b.Fatalf("create task %d: %v", i, err)
		}
	}
}

// BenchmarkListTasksReady — a status-filtered list over a 20k-task
// board (the read load: the columns render from this).
func BenchmarkListTasksReady(b *testing.B) {
	e, _ := newScaleEnv(b, 64<<20)
	e.seedReady(b, 10000, "")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := e.core.ListTasks(e.ctx(), e.board,
			model.TaskFilter{Status: "ready"}, 100, 0); err != nil {
			b.Fatalf("list ready: %v", err)
		}
	}
}

// BenchmarkAttentionView — the attention view over a board whose rows
// all sit in review (one pending decision each): the owner-queue read.
func BenchmarkAttentionView(b *testing.B) {
	e, _ := newScaleEnv(b, 64<<20)
	e.seedReady(b, 1000, "rev")
	for i := 1; i <= 1000; i++ {
		// The task keys are deterministic (board prefix + counter).
		key := fmt.Sprintf("S-%d", i)
		if _, err := e.core.ClaimTask(e.ctx(), e.board, key, "bench"); err != nil {
			b.Fatalf("claim %d: %v", i, err)
		}
		if _, err := e.core.MoveTask(e.ctx(), e.board, key, "review", "bench", nil, "bench"); err != nil {
			b.Fatalf("move %d to review: %v", i, err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := e.core.Attention(e.ctx(), e.board, "bench", 50, 0); err != nil {
			b.Fatalf("attention: %v", err)
		}
	}
}
