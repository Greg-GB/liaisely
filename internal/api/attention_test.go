// SPDX-License-Identifier: AGPL-3.0-only

// attention_test.go — the attention mark's read surfaces (M11, LIA-120,
// docs/llm-surfaces.md §4b): the mark the sweep wrote on the row is
// carried by the task JSON, listed in board stats, and counted by the
// /metrics gauge — the silent-wait signal a human or dashboard can see.
//
// The sweep itself is pinned in the logic tests (internal/logic/
// attention_test.go); TestAttentionSweepLive additionally drives the
// serve-driven tick over a live Run loop (the shortened AttentionEvery
// hook + the injected clock), including the tick's error path.
package api_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"

	_ "modernc.org/sqlite"
)

// attDo performs one raw HTTP call against ts, returning status + body.
type attEnv struct {
	ts *httptest.Server
}

func (e *attEnv) do(t *testing.T, method, path string, headers map[string]string, body []byte) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, data
}

func decode(t *testing.T, data []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("decode %T: %v (body: %s)", v, err, data)
	}
}

// lockedWriter is an io.Writer guarded for concurrent use: the test reads
// it while the server's sweep goroutine still writes (the race bar holds
// the log handler's writer up to that standard).
type lockedWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *lockedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestAttentionSurfaces(t *testing.T) {
	dir := t.TempDir()
	srv, err := api.New(api.Config{
		Database: filepath.Join(dir, "att.db"),
		Listen:   "127.0.0.1:0",
		Token:    itToken,
		Version:  "it",
		Agent:    itAgent,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	e := &attEnv{ts: ts}
	h := itHeaders(itAgent)

	// A board and a task.
	st, data := e.do(t, "POST", "/api/v1/boards", h, []byte(`{"name": "Attention"}`))
	var board model.Board
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}
	decode(t, data, &board)

	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks", h,
		[]byte(`{"title": "the silent wait"}`))
	var task model.Task
	if st != http.StatusCreated {
		t.Fatalf("create task: %d %s", st, data)
	}
	decode(t, data, &task)
	if task.AttentionReason != nil {
		t.Fatalf("fresh task carries a mark: %q", *task.AttentionReason)
	}

	// The sweep's write, as the sweep does it: a second handle on the
	// same file (the serve process's handle is the one that writes in
	// production; the logic tests own the sweep's law).
	db2, err := store.Open(filepath.Join(dir, "att.db"))
	if err != nil {
		t.Fatalf("open second handle: %v", err)
	}
	defer db2.Close()
	ctx := context.Background()
	mark := "active-stale: no row events since 2026-01-01T12:00:00Z (>=4h)"
	since := time.Date(2026, 1, 1, 16, 1, 0, 0, time.UTC)
	sinceStr := since.Format(time.RFC3339Nano)
	err = store.WriteTx(ctx, db2, func(tx *sql.Tx) error {
		trow, err := store.GetTaskByBoardKey(ctx, tx, board.Key, task.Key)
		if err != nil || trow == nil {
			return err
		}
		return store.SetAttention(ctx, tx, trow.ID, &mark, &sinceStr)
	})
	if err != nil {
		t.Fatalf("set attention: %v", err)
	}

	// 1. The task JSON carries the mark.
	st, data = e.do(t, "GET", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key, h, nil)
	var got model.Task
	if st != http.StatusOK {
		t.Fatalf("get task: %d %s", st, data)
	}
	decode(t, data, &got)
	if got.AttentionReason == nil || *got.AttentionReason != mark {
		t.Fatalf("task attention_reason = %v, want %q", got.AttentionReason, mark)
	}
	if got.AttentionSince == nil || !got.AttentionSince.Equal(since) {
		t.Fatalf("task attention_since = %v, want %v", got.AttentionSince, since)
	}

	// 2. Board stats list the marked row.
	st, data = e.do(t, "GET", "/api/v1/stats", h, nil)
	var stats model.Stats
	if st != http.StatusOK {
		t.Fatalf("stats: %d %s", st, data)
	}
	decode(t, data, &stats)
	if len(stats.Attention) != 1 || stats.Attention[0] != task.Key {
		t.Fatalf("stats.attention = %v, want [%s]", stats.Attention, task.Key)
	}

	// 3. The /metrics gauge counts the marked row (the ops surface is
	// token-gated, M12, LIA-164 — the scrape carries the token, no
	// agent).
	st, data = e.do(t, "GET", "/metrics", itHeaders(""), nil)
	if st != http.StatusOK {
		t.Fatalf("metrics: %d %s", st, data)
	}
	want := "lia_attention_rows{board=\"" + board.Key + "\"} 1"
	if !strings.Contains(string(data), want) {
		t.Fatalf("metrics missing %q:\n%s", want, data)
	}
}

// TestAttentionSweepLive — the serve-driven sweep tick over the REAL Run
// loop (autonomy §4b, the reaper's sibling): below the threshold the ticks
// run and nothing is marked; past the 720-minute blocked threshold the next
// tick writes the mark (the n > 0 log path); the tick period is the
// shortened test hook (AttentionEvery) against the injected clock — in
// production the constant rides the reaper's 60s cadence. Exactly-once: a
// tick with the mark standing writes nothing new. Error path: a
// board whose workflow no longer parses makes every tick log the
// error and write nothing (the log line is asserted, not discarded).
func TestAttentionSweepLive(t *testing.T) {
	t0 := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	clock := &advClock{now: t0}
	capLog := &lockedWriter{} // the sweep's error line is asserted, not discarded
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "att.db")
	srv, err := api.New(api.Config{
		Database:       dbPath,
		Listen:         "127.0.0.1:0",
		Token:          "att-test-token",
		Version:        "att",
		Agent:          "att",
		Clock:          clock,
		AttentionEvery: 150 * time.Millisecond,
	}, slog.New(slog.NewTextHandler(capLog, nil)))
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

	// A blocked row, silent since t0 (its only row-scoped event is the
	// creation event at t0 — the seed shape of seedClosedTask).
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	bctx := context.Background()
	wf, err := json.Marshal(model.W1Default)
	if err != nil {
		t.Fatalf("marshal workflow: %v", err)
	}
	if err := store.WriteTx(bctx, db, func(tx *sql.Tx) error {
		_, e := store.CreateBoard(bctx, tx, "att", "Attention", "ATT", string(wf), 0, 0, false, 0, 0, t0)
		return e
	}); err != nil {
		t.Fatalf("create board: %v", err)
	}
	var id int64
	if err := store.WriteTx(bctx, db, func(tx *sql.Tx) error {
		var e error
		id, e = store.CreateTask(bctx, tx, &store.TaskRow{
			Board: "att", Key: "att-1", Title: "silent blocked row",
			Status: "blocked", Priority: 2, CreatedBy: "setup", UpdatedBy: "setup",
			CreatedAt: t0, UpdatedAt: t0,
		}, nil)
		return e
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := store.WriteTx(bctx, db, func(tx *sql.Tx) error {
		_, e := store.AppendEvent(bctx, tx, "att", &id, "task_created", "setup", "{}", t0)
		return e
	}); err != nil {
		t.Fatalf("append event: %v", err)
	}

	// Below the threshold: ticks run, nothing is marked.
	time.Sleep(400 * time.Millisecond)
	if n, err := store.CountAttention(bctx, db, "att"); err != nil || n != 0 {
		t.Fatalf("no mark below the threshold: n=%d err=%v", n, err)
	}

	// Past the 720-minute blocked threshold: the next tick marks.
	clock.set(t0.Add(721 * time.Minute))
	deadline := time.Now().Add(5 * time.Second)
	for {
		row, err := store.GetTaskByBoardKey(bctx, db, "att", "att-1")
		if err == nil && row != nil && row.AttentionReason != nil {
			if !strings.HasPrefix(*row.AttentionReason, "blocked-stale") {
				t.Fatalf("mark class = %q, want the blocked-stale class", *row.AttentionReason)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no mark after the threshold (row=%+v err=%v)", row, err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Exactly-once: more ticks over the standing mark write nothing new.
	time.Sleep(400 * time.Millisecond)
	if n, err := store.CountAttention(bctx, db, "att"); err != nil || n != 1 {
		t.Fatalf("exactly-once: n=%d err=%v", n, err)
	}

	// The tick's error path, pinned deterministically (M12, LIA-243): a
	// board whose workflow no longer parses still lists in ListBoards,
	// but boardAndWorkflow fails on every subsequent tick — the sweep
	// logs the error and writes nothing. Without this phase the error
	// branch was reached only by the shutdown race (the ctx cancel
	// landing mid-tick; the captured error was "attention: list tasks:
	// context canceled"), so its coverage flipped between
	// otherwise-identical runs and broke the coverage-delta floor on
	// PRs touching server.go.
	if err := store.WriteTx(bctx, db, func(tx *sql.Tx) error {
		return store.SetBoardWorkflow(bctx, tx, "att", "{invalid")
	}); err != nil {
		t.Fatalf("corrupt workflow: %v", err)
	}
	errBy := time.Now().Add(2 * time.Second)
	for {
		if log := capLog.String(); strings.Contains(log, "level=ERROR") && strings.Contains(log, "msg=attention") {
			break
		}
		if time.Now().After(errBy) {
			t.Fatalf("no attention error after the workflow corruption (log:\n%s)", capLog.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	// The sweep errored before writing: the mark still stands.
	if n, err := store.CountAttention(bctx, db, "att"); err != nil || n != 1 {
		t.Fatalf("mark standing after the error tick: n=%d err=%v", n, err)
	}
}
