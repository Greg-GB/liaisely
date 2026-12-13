// SPDX-License-Identifier: AGPL-3.0-only

// input_cap_test.go — M13, LIA-318: the 64KB byte cap on the free-text
// mutation inputs, proven on the REST face: the wire surfaces the engine's
// refusal verbatim (the bound lives in the engine, so every face that
// drives the same Core agrees).
package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// overCap / atCap are the two probe payloads: one byte over the bound, and
// the bound itself (accepted — no behavior change under the cap).
var (
	overCap = strings.Repeat("x", 65537)
	atCap   = strings.Repeat("x", 65536)
)

// wantCapEnv asserts a 400 BAD_REQUEST envelope whose message names the
// field and the bound (the engine's named error, verbatim on the wire).
func wantCapEnv(t *testing.T, st int, data []byte, field string) {
	t.Helper()
	var env model.ErrorEnvelope
	if st != http.StatusBadRequest || json.Unmarshal(data, &env) != nil {
		t.Fatalf("want 400 envelope, got %d %s", st, data)
	}
	if env.Error.Code != model.CodeBadRequest {
		t.Fatalf("code: %q, want %q\n%s", env.Error.Code, model.CodeBadRequest, data)
	}
	want := field + " exceeds 65536 bytes"
	if !strings.Contains(env.Error.Message, want) {
		t.Fatalf("message %q must carry the named bound %q", env.Error.Message, want)
	}
}

func TestInputCapREST(t *testing.T) {
	e := newItEnv(t)

	// Setup (not the subject): a board and a task.
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "Cap Board"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks", itHeaders(itAgent),
		jsonBody(t, map[string]any{"title": "cap"}))
	var task model.Task
	if st != http.StatusCreated || json.Unmarshal(data, &task) != nil {
		t.Fatalf("create task: %d %s", st, data)
	}

	// Comment body: over the cap → 400 with the named bound; at the cap →
	// accepted (no behavior change under the cap).
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key+"/comments",
		itHeaders(itAgent), jsonBody(t, map[string]any{"body": overCap}))
	wantCapEnv(t, st, data, "comment body")
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key+"/comments",
		itHeaders(itAgent), jsonBody(t, map[string]any{"body": atCap}))
	if st != http.StatusCreated {
		t.Fatalf("cap-sized comment body must be accepted: %d %s", st, data)
	}

	// CreateTask description: over the cap → 400.
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks", itHeaders(itAgent),
		jsonBody(t, map[string]any{"title": "over", "description": overCap}))
	wantCapEnv(t, st, data, "description")

	// PatchTask note: over the cap → 400 (the field-only patch path).
	v := task.Version
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key,
		itHeaders(itAgent),
		jsonBody(t, map[string]any{"status": "ready", "note": overCap, "version": v}))
	wantCapEnv(t, st, data, "note")

	// The refusals left no state: the task is still at v1 in backlog.
	var task2 model.Task
	st, data = e.do(t, "GET", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key, itHeaders(itAgent), nil)
	if st != http.StatusOK || json.Unmarshal(data, &task2) != nil {
		t.Fatalf("get task: %d %s", st, data)
	}
	if task2.Status != "backlog" || task2.Version != 1 {
		t.Fatalf("refusals must not move the row: %+v", task2)
	}
}
