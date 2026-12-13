// SPDX-License-Identifier: AGPL-3.0-only

package a2aserver

// The watch deadline (LIA-466): the A2A caller's patience is metadata, not
// engine law. Pinned at the executor seam (the law lives here, not in the
// SDK's stream plumbing): three outcomes —
//
//  1. timeout — the deadline passes while the board task is still open: the
//     watch ends with an explicit timeout error naming the task; the board
//     task keeps its state (the workflow is untouched).
//  2. late — a terminal observed after the deadline had passed is yielded
//     with metadata[late]=true: recorded, never silently an on-time success.
//  3. no deadline — today's watch-until-terminal behavior, unchanged.

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	a2a "github.com/a2aproject/a2a-go/v2/a2a"
	a2asrv "github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// watchEnv builds a core + executor over a fresh board, no HTTP in the
// middle: the executor's sequence is driven directly with a test yield.
func watchEnv(t *testing.T) (*logic.Core, *Executor, string) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "wd.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	core := logic.New(db)
	core.SetVersion("it")
	ctx := context.Background()
	if _, err := core.CreateBoard(ctx, model.BoardSpec{
		Key: "t", Name: "t", Prefix: "T", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create board: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return core, NewExecutor(core, db, "", "a2a", log), "t"
}

// runSeq invokes the executor's sequence in a goroutine and pumps its
// (event, error) pairs into a channel the test selects on.
func runSeq(t *testing.T, e *Executor, meta map[string]any) (context.CancelFunc, <-chan [2]any) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("watch deadline probe"))
	execCtx := &a2asrv.ExecutorContext{
		Message:  msg,
		TaskID:   "wd-task",
		Metadata: meta,
	}
	seq := e.Execute(ctx, execCtx)
	out := make(chan [2]any, 8)
	go func() {
		defer close(out)
		seq(func(ev a2a.Event, err error) bool {
			out <- [2]any{ev, err}
			return err == nil
		})
	}()
	return cancel, out
}

// firstTask waits for the creation event (an A2A Task) and returns the
// board task key in its metadata.
func firstTask(t *testing.T, events <-chan [2]any) string {
	t.Helper()
	select {
	case pair := <-events:
		task, ok := pair[0].(*a2a.Task)
		if !ok {
			t.Fatalf("first event is not a Task: %v", pair)
		}
		key, _ := task.Metadata["task_key"].(string)
		if key == "" {
			t.Fatalf("no task_key in metadata: %v", task.Metadata)
		}
		return key
	case <-time.After(3 * time.Second):
		t.Fatal("no creation event")
		return ""
	}
}

func TestWatchDeadlineTimeout(t *testing.T) {
	core, e, board := watchEnv(t)
	_, events := runSeq(t, e, map[string]any{"board": board, "watch_deadline": 0.1})
	key := firstTask(t, events)
	// No board mutation from here on: the deadline (100 ms) must pass while
	// the task is open, and the watch must end with the timeout error.
	select {
	case pair := <-events:
		// The executor's yield contract carries the a2a error in the error
		// slot (yield(nil, a2aErr)); the SDK serializes it as the stream's
		// error event on the wire.
		aerr, ok := pair[1].(*a2a.Error)
		if !ok || pair[0] != nil {
			t.Fatalf("expected a timeout a2a.Error, got event=%v err=%v", pair[0], pair[1])
		}
		if !strings.Contains(aerr.Message, key) {
			t.Fatalf("timeout error must name the board task: %q", aerr.Message)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watch never ended with the timeout error")
	}
	// The board workflow is untouched: the task is still where creation
	// left it — not terminal, not moved.
	ctx := context.Background()
	ts, err := core.GetTask(ctx, board, key, "")
	if err != nil || ts.Task == nil {
		t.Fatalf("board task read: %v", err)
	}
	if ts.Task.Status == "done" || ts.Task.Status == "cancelled" {
		t.Fatalf("timeout must not touch the board workflow: task is %q", ts.Task.Status)
	}
}

func TestWatchDeadlineLate(t *testing.T) {
	core, e, board := watchEnv(t)
	_, events := runSeq(t, e, map[string]any{"board": board, "watch_deadline": 0.1})
	key := firstTask(t, events)
	// Let the deadline pass while the task is still open (no pass can see
	// both: the next pass wakes on the move that follows), then complete the
	// task: the terminal the watch observes arrived AFTER the deadline. The completed update is
	// late — flagged in metadata, not silently an on-time success.
	time.Sleep(150 * time.Millisecond)
	ctx := context.Background()
	if _, err := core.MoveTask(ctx, board, key, "done", "late test", nil, "a2a"); err != nil {
		t.Fatalf("move to done: %v", err)
	}
	select {
	case pair := <-events:
		su, ok := pair[0].(*a2a.TaskStatusUpdateEvent)
		if !ok || su.Status.State != a2a.TaskStateCompleted {
			t.Fatalf("expected the completed update, got %v", pair)
		}
		if late, _ := su.Metadata["late"].(bool); !late {
			t.Fatalf("late terminal must carry metadata[late]=true: metadata=%v", su.Metadata)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no status update after the late completion")
	}
}

func TestWatchNoDeadline(t *testing.T) {
	core, e, board := watchEnv(t)
	// No watch_deadline metadata: today's watch-until-terminal behavior —
	// the terminal is on-time, with no late flag.
	_, events := runSeq(t, e, map[string]any{"board": board})
	key := firstTask(t, events)
	ctx := context.Background()
	if _, err := core.MoveTask(ctx, board, key, "done", "on-time test", nil, "a2a"); err != nil {
		t.Fatalf("move to done: %v", err)
	}
	select {
	case pair := <-events:
		su, ok := pair[0].(*a2a.TaskStatusUpdateEvent)
		if !ok || su.Status.State != a2a.TaskStateCompleted {
			t.Fatalf("expected the completed update, got %v", pair)
		}
		if _, late := su.Metadata["late"]; late {
			t.Fatalf("an on-time terminal must not carry the late flag: metadata=%v", su.Metadata)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no status update after completion")
	}
}

// TestWatchDeadlineClamp pins the bound: a deadline beyond maxWatch is
// clamped, not rejected (a metadata typo expresses the caller's bound, it
// does not break the call).
func TestWatchDeadlineClamp(t *testing.T) {
	if got := watchDeadline(map[string]any{"watch_deadline": 1e9}); got != maxWatch {
		t.Fatalf("watchDeadline(1e9s) = %v, want the clamp %v", got, maxWatch)
	}
	if got := watchDeadline(map[string]any{"watch_deadline": 5}); got != 5*time.Second {
		t.Fatalf("watchDeadline(5s) = %v, want 5s", got)
	}
	if got := watchDeadline(map[string]any{}); got != 0 {
		t.Fatalf("watchDeadline(absent) = %v, want 0 (today's behavior)", got)
	}
}
