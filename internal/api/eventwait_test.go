// SPDX-License-Identifier: AGPL-3.0-only

// eventwait_test.go — the filtered long-poll face pin (M12, LIA-245):
// kind/actor/task WITHOUT a tail or limit is a WAIT on GET /api/v1/events
// (held until a matching event commits; a timeout is a SUCCESS with empty
// items; the caller re-polls with the same since), WITH a tail or limit it
// is the snapshot (the timeout is ignored), and a filterless request is
// byte-for-byte the unfiltered wait (the U-law). The engine's filter law
// is pinned in the logic tests; here the face's ROUTING is pinned: which
// service call each shape of request takes.
package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// fwSetup creates a board with one claimed task: board-created(1),
// task-created(2), task-moved(3), claimed(4). Returns the board key and
// the task.
func fwSetup(t *testing.T, e *itEnv) (string, model.Task) {
	t.Helper()
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "Filtered Wait"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks", itHeaders("fw-creator"),
		jsonBody(t, map[string]any{"title": "the waited task"}))
	var task model.Task
	if st != http.StatusCreated || json.Unmarshal(data, &task) != nil {
		t.Fatalf("create task: %d %s", st, data)
	}
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key, itHeaders(itAgent),
		jsonBody(t, map[string]any{"version": task.Version, "status": "ready"}))
	if st != http.StatusOK || json.Unmarshal(data, &task) != nil {
		t.Fatalf("move ready: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key+"/claim", itHeaders("fw-worker"), nil)
	if st != http.StatusOK || json.Unmarshal(data, &task) != nil {
		t.Fatalf("claim: %d %s", st, data)
	}
	return board.Key, task
}

func TestEventsFilteredWait(t *testing.T) {
	e := newItEnv(t)
	bkey, task := fwSetup(t, e)
	// board-created, task-created (by fw-creator — a DIFFERENT agent than
	// the mover, so the ready entry's fallback pool is non-empty: the
	// creator is out of it, the fixture actor is in — the LIA-807
	// creator exclusion), task-moved, fallback-fired (the unassigned
	// ready entry, the engagement decision's fallback rung), delivered
	// (the move-to-ready's delivery outcome, Ch 1+3), claimed.
	last := int64(6)

	// 1. A filter without a tail or limit is a WAIT: no matching event
	//    commits within the bound, so the call runs its full course and
	//    returns a SUCCESS with empty items and the current last seq.
	start := time.Now()
	st, data := e.do(t, "GET", "/api/v1/events?board="+bkey+"&since=4&kind=task-moved&timeout=1", itHeaders(itAgent), nil)
	var page model.EventsPage
	if st != http.StatusOK || json.Unmarshal(data, &page) != nil {
		t.Fatalf("no-match filtered wait: %d %s", st, data)
	}
	if len(page.Items) != 0 || page.LastSeq != last {
		t.Fatalf("no-match filtered wait result: %+v", page)
	}
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond {
		t.Fatalf("returned before the timeout bound: %v", elapsed)
	}

	// 2. A matching commit wakes the waiting poller; a non-matching event
	//    in flight does not consume the poll (the response carries the
	//    match alone).
	type waitResult struct {
		st   int
		data []byte
	}
	resCh := make(chan waitResult, 1)
	start = time.Now()
	go func() {
		st, data := e.do(t, "GET", "/api/v1/events?board="+bkey+"&since=4&kind=task-moved&timeout=5", itHeaders(itAgent), nil)
		resCh <- waitResult{st, data}
	}()
	time.Sleep(200 * time.Millisecond) // let the request attach
	// non-matching: a comment on the task (kind=commented).
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks/"+task.Key+"/comments", itHeaders("fw-worker"),
		jsonBody(t, map[string]any{"body": "noise in flight"}))
	if st != http.StatusCreated {
		t.Fatalf("noise comment: %d %s", st, data)
	}
	// matching: a task move (kind=task-moved). The claim bumped the
	// version, so re-get the task before the patch.
	st, data = e.do(t, "GET", "/api/v1/boards/"+bkey+"/tasks/"+task.Key, itHeaders(itAgent), nil)
	if st != http.StatusOK || json.Unmarshal(data, &task) != nil {
		t.Fatalf("re-get task: %d %s", st, data)
	}
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+bkey+"/tasks/"+task.Key, itHeaders("fw-worker"),
		jsonBody(t, map[string]any{"version": task.Version, "status": "blocked", "note": "ops wait"}))
	if st != http.StatusOK {
		t.Fatalf("match commit: %d %s", st, data)
	}
	res := <-resCh
	elapsed := time.Since(start)
	var woke model.EventsPage
	if res.st != http.StatusOK || json.Unmarshal(res.data, &woke) != nil {
		t.Fatalf("woken filtered wait: %d %s", res.st, res.data)
	}
	if len(woke.Items) != 1 || woke.Items[0].Kind != model.EventTaskMoved {
		t.Fatalf("woken filtered wait result: %+v", woke)
	}
	if elapsed < 100*time.Millisecond || elapsed > 4*time.Second {
		t.Fatalf("wake timing off: %v", elapsed)
	}
	last = woke.LastSeq

	// 3. A filter WITH a tail is the SNAPSHOT: the timeout is ignored and
	//    the committed (filtered) history returns immediately — the wait
	//    path does not take a tail, and a 55 s timeout on a snapshot must
	//    not be held.
	start = time.Now()
	st, data = e.do(t, "GET", "/api/v1/events?board="+bkey+"&kind=commented&tail=1&timeout=55", itHeaders(itAgent), nil)
	var snap model.EventsPage
	if st != http.StatusOK || json.Unmarshal(data, &snap) != nil {
		t.Fatalf("filtered snapshot: %d %s", st, data)
	}
	if len(snap.Items) != 1 || snap.Items[0].Kind != model.EventCommented {
		t.Fatalf("filtered snapshot must return the committed comment: %+v", snap)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("snapshot held on the timeout: %v", elapsed)
	}

	// 4. The filterless request is the unfiltered wait (the U-law): held
	//    for the full bound, empty items, the current last seq.
	start = time.Now()
	st, data = e.do(t, "GET", "/api/v1/events?board="+bkey+"&since="+itoa(int(last))+"&timeout=1", itHeaders(itAgent), nil)
	page = model.EventsPage{}
	if st != http.StatusOK || json.Unmarshal(data, &page) != nil {
		t.Fatalf("unfiltered wait: %d %s", st, data)
	}
	if len(page.Items) != 0 || page.LastSeq != last {
		t.Fatalf("unfiltered wait result: %+v", page)
	}
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond {
		t.Fatalf("returned before the timeout bound: %v", elapsed)
	}

	// 5. The tail+since law still guards the snapshot: 400, unchanged.
	st, data = e.do(t, "GET", "/api/v1/events?board="+bkey+"&since=1&tail=1", itHeaders(itAgent), nil)
	wantEnv(t, st, data, http.StatusBadRequest, model.CodeBadRequest)
}

// TestEventsCursorlessTail — LIA-652: a cursorless GET /api/v1/events (no
// since) is the TAIL of the log — the last 200 events (the engine's
// MaxEventBatch), chronological — not the head: a new client wants the
// recent state, not the log's first day. On a 250-event board the
// cursorless read returns 51..250, while the explicit cursor (since=1)
// keeps the head replay untouched (2..201).
func TestEventsCursorlessTail(t *testing.T) {
	e := newItEnv(t)
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "Tail Board"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	// 249 tasks: the board's log is board-created(1) + 249
	// task-created(2..250) = 250 events.
	for i := 1; i <= 249; i++ {
		st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks", itHeaders(itAgent),
			jsonBody(t, map[string]any{"title": fmt.Sprintf("tail seed %d", i)}))
		if st != http.StatusCreated {
			t.Fatalf("seed task %d: %d %s", i, st, data)
		}
	}

	// The cursorless read (timeout=0: no wait): the tail of the log — the
	// last 200 (51..250), chronological — not the head (1..200).
	st, data = e.do(t, "GET", "/api/v1/events?board="+board.Key+"&timeout=0", itHeaders(itAgent), nil)
	var page model.EventsPage
	if st != http.StatusOK || json.Unmarshal(data, &page) != nil {
		t.Fatalf("cursorless: %d %s", st, data)
	}
	if len(page.Items) != 200 || page.Items[0].Seq != 51 || page.Items[199].Seq != 250 {
		t.Fatalf("cursorless window: %d items, first %d, last %d",
			len(page.Items), page.Items[0].Seq, page.Items[len(page.Items)-1].Seq)
	}
	if page.LastSeq != 250 {
		t.Fatalf("last seq: %+v", page)
	}

	// The explicit cursor is untouched: since=1 replays the head (2..201).
	st, data = e.do(t, "GET", "/api/v1/events?board="+board.Key+"&since=1&timeout=0", itHeaders(itAgent), nil)
	page = model.EventsPage{}
	if st != http.StatusOK || json.Unmarshal(data, &page) != nil {
		t.Fatalf("cursor: %d %s", st, data)
	}
	if len(page.Items) != 200 || page.Items[0].Seq != 2 || page.Items[199].Seq != 201 {
		t.Fatalf("cursor window: %d items, first %d, last %d",
			len(page.Items), page.Items[0].Seq, page.Items[len(page.Items)-1].Seq)
	}
}
