// SPDX-License-Identifier: AGPL-3.0-only

// report_test.go — the LIA-247 wire pin: the /report route returns
// exactly the pure Compose over the same board state and the same
// (explicit) window (the digest pin's law, LIA-262): the wire numbers
// are the Compose numbers. The route takes the window from the query, so
// the test pins both ends far apart: every event lands in the window,
// on both sides, deterministically.
package api_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/report"
)

func TestBoardReportMatchesCompose(t *testing.T) {
	e := newItEnv(t)
	h := itHeaders(itAgent)

	st, data := e.do(t, "POST", "/api/v1/boards", h,
		jsonBody(t, map[string]any{"name": "Report Board"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	// Two rows: A runs the full path to done (move ready, claim, evidence
	// note); B stays in the start role (the oldest waiting row).
	var first model.Task
	for i, title := range []string{"A", "B"} {
		st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks", h,
			jsonBody(t, map[string]any{"title": title}))
		if st != http.StatusCreated {
			t.Fatalf("create task %s: %d %s", title, st, data)
		}
		if i == 0 {
			if json.Unmarshal(data, &first) != nil {
				t.Fatalf("decode created task: %s", data)
			}
		}
	}
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+board.Key+"/tasks/"+first.Key, h,
		jsonBody(t, map[string]any{"status": "ready", "version": first.Version}))
	if st != http.StatusOK {
		t.Fatalf("move ready: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+first.Key+"/claim", h, nil)
	if st != http.StatusOK {
		t.Fatalf("claim: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+first.Key+"/done", h,
		jsonBody(t, map[string]any{"note": "evidence"}))
	if st != http.StatusOK {
		t.Fatalf("done: %d %s", st, data)
	}

	// The route: explicit window, both ends far apart.
	const wq = "?since=2000-01-01T00:00:00Z&until=2100-01-01T00:00:00Z"
	st, data = e.do(t, "GET", "/api/v1/boards/"+board.Key+"/report"+wq, h, nil)
	var got report.Report
	if st != http.StatusOK || json.Unmarshal(data, &got) != nil {
		t.Fatalf("report route: %d %s", st, data)
	}

	// The same state, read the way Compose wants it: the workflow,
	// every task, every event.
	st, data = e.do(t, "GET", "/api/v1/boards/"+board.Key, h, nil)
	var fresh model.Board
	if st != http.StatusOK || json.Unmarshal(data, &fresh) != nil {
		t.Fatalf("get board: %d %s", st, data)
	}
	st, data = e.do(t, "GET", "/api/v1/boards/"+board.Key+"/tasks", h, nil)
	var tasks model.Page[model.Task]
	if st != http.StatusOK || json.Unmarshal(data, &tasks) != nil {
		t.Fatalf("list tasks: %d %s", st, data)
	}
	st, data = e.do(t, "GET", "/api/v1/events?board="+board.Key+"&since=0", h, nil)
	var evs model.EventsPage
	if st != http.StatusOK || json.Unmarshal(data, &evs) != nil {
		t.Fatalf("events: %d %s", st, data)
	}
	t0, _ := time.Parse(time.RFC3339, "2000-01-01T00:00:00Z")
	t1, _ := time.Parse(time.RFC3339, "2100-01-01T00:00:00Z")
	want := report.Compose(board.Key, fresh.Workflow, tasks.Items, evs.Items, report.Window{Since: &t0, Until: t1})

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("report mismatch:\nroute:   %+v\ncompose: %+v", got, want)
	}
	// Sanity: the fixture's shape is what the report implies.
	if got.Done != 1 || got.Cancelled != 0 {
		t.Fatalf("done/cancelled = %d/%d, want 1/0", got.Done, got.Cancelled)
	}
	if got.OldestWaiting == nil || got.OldestWaiting.Key == first.Key {
		t.Fatalf("oldest waiting = %+v, want the untouched row", got.OldestWaiting)
	}

	// The error law: a bad window instant is a 400, a missing board a 404.
	for q, want := range map[string]int{
		"?since=not-a-time": http.StatusBadRequest,
		"?until=not-a-time": http.StatusBadRequest,
	} {
		st, _ = e.do(t, "GET", "/api/v1/boards/"+board.Key+"/report"+q, h, nil)
		if st != want {
			t.Fatalf("report%s: %d, want %d", q, st, want)
		}
	}
	st, _ = e.do(t, "GET", "/api/v1/boards/nope/report", h, nil)
	if st != http.StatusNotFound {
		t.Fatalf("missing board: %d, want 404", st)
	}
}
