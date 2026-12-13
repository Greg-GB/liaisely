// SPDX-License-Identifier: AGPL-3.0-only

// subtree_test.go — the subtree bulk move (LIA-251) over the REST wire:
// the batch route's contract — 200 with the per-row report even when rows
// were refused (refusal is data), 400 for the request's own errors, 404
// for an unknown root. Spec-independent like the rest of I1; I10 pins the
// openapi.json side.
package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

func TestRestSubtreeMove(t *testing.T) {
	e := newItEnv(t)

	// A board with a three-row tree: root (backlog) + c1 (done, terminal)
	// + c2 (backlog). c1's pre-run done move did not roll the root up
	// (c2 was not terminal yet); c2's in-run terminal move does — the
	// rollup law is not bypassed by the bulk path, so the root ends at
	// done by the reflex and its own move is refused (terminal is final).
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "Subtree"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	bkey := board.Key
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks", itHeaders(itAgent),
		jsonBody(t, map[string]any{"title": "root"}))
	var root model.Task
	if st != http.StatusCreated || json.Unmarshal(data, &root) != nil {
		t.Fatalf("create root: %d %s", st, data)
	}
	var c1, c2 model.Task
	for _, title := range []string{"c1", "c2"} {
		st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks", itHeaders(itAgent),
			jsonBody(t, map[string]any{"title": title, "parent": root.Key}))
		var tt model.Task
		if st != http.StatusCreated || json.Unmarshal(data, &tt) != nil {
			t.Fatalf("create %s: %d %s", title, st, data)
		}
		if title == "c1" {
			c1 = tt
		} else {
			c2 = tt
		}
	}
	// c1 → done (the pre-run terminal row).
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks/"+c1.Key+"/done", itHeaders(itAgent),
		jsonBody(t, map[string]any{"note": "evidence"}))
	if st != http.StatusOK {
		t.Fatalf("done c1: %d %s", st, data)
	}

	// The bulk move: 200 with the report. Per-row legality: c1 is refused
	// (terminal is final), c2 moves, the reflex ends the root at done, and
	// the root's own move is refused — refusal is data, not an HTTP error.
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks/"+root.Key+"/subtree/move",
		itHeaders(itAgent), jsonBody(t, map[string]any{"status": "cancelled"}))
	if st != http.StatusOK {
		t.Fatalf("subtree move: %d %s", st, data)
	}
	var rep model.SubtreeMoveReport
	if err := json.Unmarshal(data, &rep); err != nil {
		t.Fatalf("report is not JSON: %v\nbody: %s", err, data)
	}
	if rep.Succeeded != 1 || rep.Refused != 2 || len(rep.Rows) != 3 {
		t.Fatalf("report: %+v", rep)
	}
	// Post-order: c1, c2, root.
	if rep.Rows[0].Key != c1.Key || rep.Rows[0].OK || rep.Rows[0].Code != model.CodeForbiddenTransition {
		t.Fatalf("row 0: %+v, want c1 refused FORBIDDEN_TRANSITION", rep.Rows[0])
	}
	if rep.Rows[0].From != "done" {
		t.Fatalf("c1 from = %q, want done", rep.Rows[0].From)
	}
	if rep.Rows[1].Key != c2.Key || !rep.Rows[1].OK || rep.Rows[1].From != "backlog" {
		t.Fatalf("row 1: %+v, want c2 ok from backlog", rep.Rows[1])
	}
	if rep.Rows[2].Key != root.Key || rep.Rows[2].OK || rep.Rows[2].From != "done" {
		t.Fatalf("row 2: %+v, want the root refused, from done (rolled up by the reflex)", rep.Rows[2])
	}

	// Missing status → 400 (the request's own error, not a refusal).
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks/"+root.Key+"/subtree/move",
		itHeaders(itAgent), jsonBody(t, map[string]any{"note": "n"}))
	wantEnv(t, st, data, http.StatusBadRequest, model.CodeBadRequest)

	// Unknown root → 404.
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks/SUB-99/subtree/move",
		itHeaders(itAgent), jsonBody(t, map[string]any{"status": "cancelled"}))
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)

	// The Remote client over the same wire: the report decodes, the
	// engine's NOT_FOUND maps to the canonical error (the CLI face rides
	// this client in remote mode).
	remote := api.NewRemote(e.ts.URL, itToken, itAgent)
	rep2, err := remote.SubtreeMove(context.Background(), bkey, root.Key, "cancelled", "", itAgent)
	if err != nil {
		t.Fatalf("remote subtree move: %v", err)
	}
	if rep2.Succeeded != 0 || rep2.Refused != 3 || len(rep2.Rows) != 3 {
		t.Fatalf("remote report: %+v", rep2)
	}
	// The error is named (not an if-init): the init variable would not
	// be visible past the if, and the code check needs it.
	var err404 error
	_, err404 = remote.SubtreeMove(context.Background(), bkey, "SUB-99", "cancelled", "", itAgent)
	if err404 == nil {
		t.Fatal("remote subtree move on an unknown root must fail")
	}
	if ce, ok := model.As(err404); !ok || ce.Code != model.CodeNotFound {
		t.Fatalf("remote unknown root: %v, want NOT_FOUND", err404)
	}
}
