// SPDX-License-Identifier: AGPL-3.0-only

// remoteeventwait_test.go — the Remote client's filtered long-poll
// (M12, LIA-245): the wire pin for the kind/actor/task parameters on the
// board-level wait. The filter parameters ride the /events query only
// when set, so an empty filter is byte-for-byte the unfiltered wait's
// wire format (the same parity law as the claim label). The engine's
// wait law is pinned in the logic tests and the face's routing in the
// REST pin; here the client is exercised end to end against a live
// server: the filtered wait is woken by the matching commit, and the
// captured request strings pin the wire.
package api_test

import (
	"context"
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
	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
)

func TestRemoteWaitEventsFiltered(t *testing.T) {
	dir := t.TempDir()
	srv, err := api.New(api.Config{
		Database: filepath.Join(dir, "remoteeventwait.db"),
		Listen:   "127.0.0.1:0",
		Token:    itToken,
		Version:  "it",
		Agent:    itAgent,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	// Capture the /events request strings (the wire pin). The wait wire
	// always carries since; the context-pack activity read (tail+task,
	// no since — what GetTask's event list hits) is excluded.
	var (
		mu    sync.Mutex
		waits []string
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/events") &&
			r.URL.Query().Get("since") != "" {
			mu.Lock()
			waits = append(waits, r.URL.Path+"?"+r.URL.RawQuery)

			mu.Unlock()
		}
		srv.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	ctx := context.Background()
	remote := api.NewRemote(ts.URL, itToken, itAgent)

	board, err := remote.CreateBoard(ctx, model.BoardSpec{
		Key: "rwe", Name: "Remote Wait Events", Prefix: "RWE", Workflow: model.W1Default,
	}, itAgent)
	if err != nil {
		t.Fatalf("create board: %v", err)
	}
	task, err := remote.CreateTask(ctx, board.Key, model.TaskSpec{Title: "the waited task"}, itAgent)
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	v := task.Version
	if _, err := remote.PatchTask(ctx, board.Key, task.Key,
		logic.TaskPatch{Status: "ready"}, &v, itAgent); err != nil {
		t.Fatalf("move ready: %v", err)
	}
	// Board log: board-created(1), task-created(2), task-moved(3).
	since := int64(3)

	// 1. The filtered wait is woken by the matching commit (a task
	//    move) and returns the match alone.
	type pageResult struct {
		page *model.EventsPage
		err  error
	}
	resCh := make(chan pageResult, 1)
	start := time.Now()
	go func() {
		page, err := remote.WaitEventsFiltered(ctx, board.Key, since, 5*time.Second, model.EventFilter{
			Kind: string(model.EventTaskMoved),
		})
		resCh <- pageResult{page, err}
	}()
	time.Sleep(150 * time.Millisecond) // let the request attach
	// The client's patch does not advance the caller's version pointer,
	// so re-read the task for the current version before the match commit.
	state, err := remote.GetTask(ctx, board.Key, task.Key, "")
	if err != nil {
		t.Fatalf("re-get task: %v", err)
	}
	if _, err := remote.PatchTask(ctx, board.Key, task.Key,
		logic.TaskPatch{Status: "blocked", Note: "ops wait"}, &state.Task.Version, itAgent); err != nil {
		t.Fatalf("match commit: %v", err)
	}
	res := <-resCh
	if res.err != nil {
		t.Fatalf("filtered wait: %v", res.err)
	}
	if len(res.page.Items) != 1 || res.page.Items[0].Kind != model.EventTaskMoved {
		t.Fatalf("filtered wait result: %+v", res.page)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("wake timing off: %v", elapsed)
	}

	// 2. The wire: the filter rides the query; an empty filter is
	//    byte-for-byte the unfiltered wait's format.
	mu.Lock()
	got := waits
	mu.Unlock()
	if len(got) != 1 || !strings.Contains(got[0], "kind=task-moved") || !strings.Contains(got[0], "board="+board.Key) {
		t.Fatalf("filtered wire: %v", got)
	}

	// 3. No match within the bound: empty items, a SUCCESS.
	page, err := remote.WaitEventsFiltered(ctx, board.Key, res.page.LastSeq, time.Second, model.EventFilter{
		Kind: "auto-merge",
	})
	if err != nil {
		t.Fatalf("no-match filtered wait: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("no-match filtered wait: %+v", page)
	}

	// 4. Wire parity: the unfiltered wait and the zero-filter wait send
	//    the identical query string.
	if _, err := remote.WaitEvents(ctx, board.Key, page.LastSeq, time.Second); err != nil {
		t.Fatalf("unfiltered wait: %v", err)
	}
	if _, err := remote.WaitEventsFiltered(ctx, board.Key, page.LastSeq, time.Second, model.EventFilter{}); err != nil {
		t.Fatalf("zero-filter wait: %v", err)
	}
	mu.Lock()
	got = waits
	mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("requests seen: %v", got)
	}
	if got[2] != got[3] {
		t.Fatalf("zero-filter wire must equal the unfiltered one:\n%s\n%s", got[2], got[3])
	}

	// 5. The actor and task branches ride the query too.
	if _, err := remote.WaitEventsFiltered(ctx, board.Key, page.LastSeq, time.Second, model.EventFilter{
		Actor: "nobody", Task: task.Key,
	}); err != nil {
		t.Fatalf("actor+task wait: %v", err)
	}
	mu.Lock()
	got = waits
	mu.Unlock()
	if len(got) != 5 {
		t.Fatalf("requests seen: %v", got)
	}
	if !strings.Contains(got[4], "actor=nobody") || !strings.Contains(got[4], "task="+task.Key) {
		t.Fatalf("actor+task wire: %v", got[4])
	}
}
