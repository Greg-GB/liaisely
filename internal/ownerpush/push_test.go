// SPDX-License-Identifier: AGPL-3.0-only

// push_test.go — the owner push channel (LIA-440,
// docs/llm-surfaces.md §4b): hermetic tests over a real engine on a
// temp DB and an httptest target.
//
// The acceptance's three behaviors, pinned:
//   - gate off = zero outbound calls (a zero Config is OFF — the api
//     layer never constructs the Pusher, here Enabled is false);
//   - on = the envelope shape (board, task, condition, seq — plus mark
//     when the condition is an attention mark);
//   - a failing target = the board-visible mark (one owner-push-failed
//     per trigger per quiet window, the class in the data), no crash
//     loop (the serial tick keeps delivering after the target
//     recovers).
package ownerpush

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// env bundles an engine on a temp DB, its board key, and the target's
// captured deliveries.
type env struct {
	core   *logic.Core
	db     *store.DB
	board  string
	pushes []map[string]any // the captured envelopes, in order
	mu     sync.Mutex
	srv    *httptest.Server
}

// newEnv builds an isolated engine with one W1 board and a webhook
// target that answers the given status and records every envelope.
// The channel is NOT started: the test calls e.start.
func newEnv(t *testing.T, status int) *env {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	core := logic.New(db)
	core.SetVersion("test")
	e := &env{core: core, db: db, board: "t"}
	if _, err := core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: e.board, Name: e.board, Prefix: "T", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create board: %v", err)
	}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		if err := json.Unmarshal(body, &m); err == nil {
			e.mu.Lock()
			e.pushes = append(e.pushes, m)
			e.mu.Unlock()
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *env) ctx() context.Context { return context.Background() }

// start runs the channel against e.srv (a 20ms cadence).
func (e *env) start(t *testing.T) {
	t.Helper()
	p := New(Config{URL: e.srv.URL, Interval: 20 * time.Millisecond}, e.db, e.core, testLogger())
	ctx, cancel := context.WithCancel(e.ctx())
	t.Cleanup(cancel)
	go p.Run(ctx)
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// createRow makes one task on the board (its key for pushes).
func (e *env) createRow(t *testing.T) string {
	t.Helper()
	task, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{Title: "row"}, "setup")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	return task.Key
}

// appendRaw writes one raw activity-log event (the trigger's shape):
// the channel reads the log, not the writer, so the tests drive the
// trigger directly with the pinned event shapes.
func (e *env) appendRaw(t *testing.T, taskKey, kind, dataJSON string) {
	t.Helper()
	tk, err := store.GetTaskByBoardKey(e.ctx(), e.db, e.board, taskKey)
	if err != nil || tk == nil {
		t.Fatalf("load task for event: %v", err)
	}
	id := tk.ID
	err = store.WriteTx(e.ctx(), e.db, func(tx *sql.Tx) error {
		_, err := store.AppendEvent(e.ctx(), tx, e.board, &id, kind, "board", dataJSON, time.Now())
		return err
	})
	if err != nil {
		t.Fatalf("append event: %v", err)
	}
}

// waitFor polls until wantPushes envelopes (or the deadline) arrive.
func (e *env) waitFor(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		got := len(e.pushes)
		e.mu.Unlock()
		if got >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d deliveries, have %d: %v", n, len(e.pushes), e.pushes)
}

// kinds returns one kind's events on the board's log (owner-push or
// owner-push-failed).
func (e *env) kinds(t *testing.T, kind string) []*store.Event {
	t.Helper()
	evs, err := store.ListEventsFiltered(e.ctx(), e.db, model.EventFilter{
		Board: e.board, Kind: kind, Tail: 50,
	})
	if err != nil {
		t.Fatalf("list %s events: %v", kind, err)
	}
	return evs
}

// TestGateOff — a zero Config is OFF: not enabled, nothing to run.
func TestGateOff(t *testing.T) {
	if (Config{}).Enabled() {
		t.Fatal("zero Config must be OFF (no goroutine, zero outbound calls)")
	}
}

// TestDeliverEnvelopeShape — the three wake classes, the envelope's
// exact fields, and the delivery record (board-visible, board actor).
func TestDeliverEnvelopeShape(t *testing.T) {
	e := newEnv(t, http.StatusOK)
	e.start(t)
	key := e.createRow(t)

	// 1. attention-mark: a task-patched carrying a non-null mark.
	e.appendRaw(t, key, "task-patched", `{"fields":{"attention_reason":"blocked-stale: waiting on the owner"}}`)
	// 2. awaiting-merge: the row enters the active role, then its PR
	// fact enters the open state.
	if _, err := e.core.MoveTask(e.ctx(), e.board, key, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("ready row: %v", err)
	}
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key, "setup"); err != nil {
		t.Fatalf("claim row: %v", err)
	}
	e.appendRaw(t, key, "pr-fact", `{"pr":"7","from":null,"to":"open"}`)
	// The row sits in the merge queue for a measurable interval (the
	// production case): wait for its push before the row leaves the
	// active role.
	e.waitFor(t, 2)
	// 3. terminal: the row moves to the done role (a real engine move).
	done, err := e.core.Done(e.ctx(), e.board, key, "done note", nil, "setup")
	if err != nil || done.Status != "done" {
		t.Fatalf("done row: status=%v err=%v", done.Status, err)
	}
	e.waitFor(t, 3)
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.pushes) != 3 {
		t.Fatalf("deliveries = %d, want 3: %v", len(e.pushes), e.pushes)
	}
	// 1.
	if e.pushes[0]["board"] != "t" || e.pushes[0]["task"] != key ||
		e.pushes[0]["condition"] != "attention-mark" ||
		e.pushes[0]["mark"] != "blocked-stale: waiting on the owner" {
		t.Fatalf("attention envelope: %v", e.pushes[0])
	}
	// 2.
	if e.pushes[1]["condition"] != "awaiting-merge" {
		t.Fatalf("awaiting-merge envelope: %v", e.pushes[1])
	}
	if _, hasMark := e.pushes[1]["mark"]; hasMark {
		t.Fatal("awaiting-merge envelope must not carry a mark")
	}
	// 3.
	if e.pushes[2]["condition"] != "terminal" {
		t.Fatalf("terminal envelope: %v", e.pushes[2])
	}
	// Every envelope carries the trigger's seq (> 0) and an at stamp.
	for i, m := range e.pushes {
		if s, ok := m["seq"].(float64); !ok || s <= 0 {
			t.Fatalf("envelope %d seq: %v", i, m["seq"])
		}
		if m["at"] == "" {
			t.Fatalf("envelope %d at: %v", i, m)
		}
	}

	// The delivery record: one owner-push event per delivery, board
	// actor (board-push), the trigger's seq in the data.
	recs := e.kinds(t, string(model.EventOwnerPush))
	if len(recs) != 3 {
		t.Fatalf("delivery records = %d, want 3", len(recs))
	}
	for _, r := range recs {
		if r.Actor != model.PushActor {
			t.Fatalf("record actor = %q, want %q", r.Actor, model.PushActor)
		}
	}
}

// TestNonWakeEventsAreNotPushed — a mark CLEAR (attention_reason
// null), a pr-fact open on a NON-active row, and a move to a
// non-terminal status produce no delivery.
//
// The tick is called SYNCHRONOUSLY, not through the channel goroutine:
// the original shape (start the channel, sleep 300ms, assert silence)
// passed vacuously under load — when the goroutine did not get
// scheduled inside the window the tick never ran, the non-wake
// classification branches never executed, and the test passed without
// testing anything (and, measured by TestCoverageFloors, the package's
// coverage lost those statements — the class of the 2026-12-19 bar
// transient, which did not reproduce under five full-capture runs). The
// cursor-advance check pins that the tick actually processed the log:
// a silence assertion is only meaningful if the tick saw the events.
func TestNonWakeEventsAreNotPushed(t *testing.T) {
	e := newEnv(t, http.StatusOK)
	key := e.createRow(t)
	e.appendRaw(t, key, "task-patched", `{"fields":{"attention_reason":null}}`)
	e.appendRaw(t, key, "pr-fact", `{"pr":"7","from":null,"to":"open"}`) // unclaimed row: not active
	e.appendRaw(t, key, "task-moved", `{"from":"backlog","to":"ready"}`)

	// The precondition, pinned: the three non-wake events are on the
	// log (a silence assertion is only meaningful if the events exist —
	// without this pin, deleting the appends above would leave a test
	// that passes without testing the law).
	evs, err := store.ListEvents(e.ctx(), e.db, e.board, 0, 200)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var lastSeq int64
	kinds := map[string]bool{}
	for _, ev := range evs {
		if ev.Seq > lastSeq {
			lastSeq = ev.Seq
		}
		if ev.TaskKey != nil && *ev.TaskKey == key {
			kinds[ev.Kind] = true
		}
	}
	for _, want := range []string{string(model.EventTaskPatched), string(model.EventPRFact), string(model.EventTaskMoved)} {
		if !kinds[want] {
			t.Fatalf("precondition: event kind %q missing from the log", want)
		}
	}

	// Run is the only PRODUCTION caller of the tick path; the test is
	// in-package, so it drives the tick directly — one synchronous tick
	// over the whole log, deterministic under any load.
	p := New(Config{URL: e.srv.URL, Interval: 20 * time.Millisecond}, e.db, e.core, testLogger())
	var cursor int64
	p.tick(e.ctx(), &cursor)
	// The consumption pin: the tick consumed the log to its last seq —
	// the classification law ran over every appended event (a short-
	// circuiting or dead tick fails here, not silently).
	if cursor != lastSeq {
		t.Fatalf("the tick consumed to seq %d, want %d: the classification law did not run over the log", cursor, lastSeq)
	}
	e.mu.Lock()
	n := len(e.pushes)
	e.mu.Unlock()
	if n != 0 {
		t.Fatalf("non-wake events pushed %d deliveries: %v", n, e.pushes)
	}
}

// TestFailingTargetLeavesMark — the §4b law: a failing target leaves a
// board-visible mark (the class in the data), rate-limited to one per
// trigger per quiet window; the channel does not crash-loop — after
// the target recovers, the held trigger delivers.
func TestFailingTargetLeavesMark(t *testing.T) {
	// The target: 500 while failing, 200 after recovery.
	var mu sync.Mutex
	failing := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		bad := failing
		mu.Unlock()
		if bad {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)

	e := newEnv(t, http.StatusOK)
	key := e.createRow(t)
	// The channel points at the flaky target (e's own target stays
	// unused: this test drives its own pusher).
	p := New(Config{URL: srv.URL, Interval: 20 * time.Millisecond}, e.db, e.core, testLogger())
	ctx, cancel := context.WithCancel(e.ctx())
	t.Cleanup(cancel)
	go p.Run(ctx)

	e.appendRaw(t, key, "task-patched", `{"fields":{"attention_reason":"review-stale: two days"}}`)
	// Wait for the first failure mark.
	deadline := time.Now().Add(5 * time.Second)
	for len(e.kinds(t, string(model.EventOwnerPushFailed))) < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("no failure mark within 5s")
		}
		time.Sleep(20 * time.Millisecond)
	}
	marks := e.kinds(t, string(model.EventOwnerPushFailed))
	if marks[0].Actor != model.PushActor {
		t.Fatalf("failure mark actor = %q, want %q", marks[0].Actor, model.PushActor)
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(marks[0].DataJSON), &data); err != nil {
		t.Fatalf("failure mark data: %v", err)
	}
	if data["class"] != ClassUnreachable || data["condition"] != "attention-mark" {
		t.Fatalf("failure mark data = %v, want class unreachable + condition attention-mark", data)
	}
	// The held trigger: no delivery record yet.
	if recs := e.kinds(t, string(model.EventOwnerPush)); len(recs) != 0 {
		t.Fatalf("failing target delivered: %d records", len(recs))
	}
	// Several more failing ticks: the mark stays rate-limited (one).
	time.Sleep(250 * time.Millisecond)
	if got := len(e.kinds(t, string(model.EventOwnerPushFailed))); got != 1 {
		t.Fatalf("failure marks = %d, want 1 (the quiet window)", got)
	}
	// Recovery: the target answers 200 — the held trigger delivers and
	// the channel is alive (no crash loop).
	mu.Lock()
	failing = false
	mu.Unlock()
	deadline = time.Now().Add(5 * time.Second)
	for len(e.kinds(t, string(model.EventOwnerPush))) < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("no post-recovery delivery within 5s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestResumeCursor — a restart does not redeliver: a trigger already
// delivered is skipped (the cursor resumes from the durable log); a
// trigger PENDING at restart (its delivery failed) is retried.
func TestResumeCursor(t *testing.T) {
	e := newEnv(t, http.StatusOK)
	key := e.createRow(t)
	p := New(Config{URL: e.srv.URL, Interval: 20 * time.Millisecond}, e.db, e.core, testLogger())
	ctx, cancel := context.WithCancel(e.ctx())
	t.Cleanup(cancel)
	go p.Run(ctx)
	e.appendRaw(t, key, "task-patched", `{"fields":{"attention_reason":"one"}}`)
	e.waitFor(t, 1)
	// Stop the channel (its ctx cancels) and restart a fresh one.
	cancel()
	time.Sleep(50 * time.Millisecond)
	e.start(t)
	// The first trigger must NOT be redelivered; a new one must be.
	e.appendRaw(t, key, "task-patched", `{"fields":{"attention_reason":"two"}}`)
	e.waitFor(t, 2)
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.pushes) != 2 {
		t.Fatalf("deliveries after restart = %d, want 2 (no redelivery): %v", len(e.pushes), e.pushes)
	}
	if e.pushes[0]["mark"] != "one" || e.pushes[1]["mark"] != "two" {
		t.Fatalf("delivery order after restart: %v", e.pushes)
	}
}
