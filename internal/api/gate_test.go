// SPDX-License-Identifier: AGPL-3.0-only

// gate_test.go — the caller-class face of the pre-end gate law (M12,
// LIA-142, docs/engine-law.md §4): the REST face resolves the
// caller class from the token — the shared (operator) credential may set
// the workflow's gate field; a personal (agent) token may not. The wire
// body is unchanged; the class is a server-side fact.
package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// gatedW1 is W1Default with the given gate command on the primary end.
func gatedW1(cmd string) model.Workflow {
	wf := model.W1Default
	wf.Statuses = append([]model.Status(nil), wf.Statuses...)
	for i := range wf.Statuses {
		if wf.Statuses[i].Key == "done" {
			wf.Statuses[i].Gate = &model.GateConf{Cmd: cmd}
		}
	}
	return wf
}

// makeGateBoard creates a fresh board and returns its key.
func makeGateBoard(t *testing.T, e *itEnv, key string) {
	t.Helper()
	status, d := e.do(t, "POST", "/api/v1/boards", itHeaders("gate-setup"),
		[]byte(`{"name":"gate board","key":"`+key+`"}`))
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("create board: %d %s", status, d)
	}
}

// putWorkflow is one PUT /boards/{key}/workflow with the given headers.
func putWorkflow(t *testing.T, e *itEnv, key string, wf model.Workflow, headers map[string]string) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"workflow": wf})
	if err != nil {
		t.Fatalf("marshal workflow: %v", err)
	}
	return e.do(t, "PUT", "/api/v1/boards/"+key+"/workflow", headers, body)
}

func TestSetWorkflowGateCallerClass(t *testing.T) {
	e := newItEnv(t)
	const bk = "gated"
	makeGateBoard(t, e, bk)

	// Agent class (personal token): the gate field is refused — 403
	// FORBIDDEN — and the workflow is unchanged.
	agentTok := issueToken(t, e, "worker")
	agentHdr := map[string]string{"Authorization": "Bearer " + agentTok, "X-Agent": "worker"}
	status, data := putWorkflow(t, e, bk, gatedW1("/opt/checks/gate.sh"), agentHdr)
	wantEnv(t, status, data, http.StatusForbidden, model.CodeForbidden)
	var got model.Board
	if st, db := e.do(t, "GET", "/api/v1/boards/"+bk, itHeaders("worker"), nil); st != http.StatusOK {
		t.Fatalf("board read: %d %s", st, db)
	} else if err := json.Unmarshal(db, &got); err != nil {
		t.Fatalf("board body: %v", err)
	}
	if st, _ := got.Workflow.Status("done"); st.Gate != nil {
		t.Fatalf("refused gate must not be set by the agent class: %+v", st)
	}

	// Agent class, a NON-gate edit: unaffected.
	plain := model.W1Default
	plain.Statuses = append([]model.Status(nil), plain.Statuses...)
	plain.Statuses[1].Label = "Ready (relaxed)"
	status, data = putWorkflow(t, e, bk, plain, agentHdr)
	if status != http.StatusOK {
		t.Fatalf("agent non-gate edit: %d %s", status, data)
	}

	// Operator class (the shared token): the gate field lands.
	status, data = putWorkflow(t, e, bk, gatedW1("/bin/true"), itHeaders("op"))
	if status != http.StatusOK {
		t.Fatalf("operator gate set: %d %s", status, data)
	}
	st, db := e.do(t, "GET", "/api/v1/boards/"+bk, itHeaders("worker"), nil)
	if st != http.StatusOK {
		t.Fatalf("board read: %d %s", st, db)
	}
	if err := json.Unmarshal(db, &got); err != nil {
		t.Fatalf("board body: %v", err)
	}
	if gs, _ := got.Workflow.Status("done"); gs.Gate == nil || gs.Gate.Cmd != "/bin/true" {
		t.Fatalf("operator-class gate must land: %+v", gs)
	}

	// Operator class clears it again; the agent class still cannot set.
	status, data = putWorkflow(t, e, bk, plain, itHeaders("op"))
	if status != http.StatusOK {
		t.Fatalf("operator gate clear: %d %s", status, data)
	}
	status, data = putWorkflow(t, e, bk, gatedW1("/opt/checks/gate.sh"), agentHdr)
	wantEnv(t, status, data, http.StatusForbidden, model.CodeForbidden)
}

// A gated move refusal is a state-based 409 on the wire (GATE_FAILED,
// next to its sibling refusal codes) — end to end, through the real
// runner (a /bin/false gate).
func TestGateFailedStatusMapping(t *testing.T) {
	e := newItEnv(t)
	const bk = "gatedm"
	makeGateBoard(t, e, bk)
	if status, d := putWorkflow(t, e, bk, gatedW1("/bin/false"), itHeaders("op")); status != http.StatusOK {
		t.Fatalf("set /bin/false gate: %d %s", status, d)
	}
	status, d := e.do(t, "POST", "/api/v1/boards/"+bk+"/tasks", itHeaders("op"), []byte(`{"title":"gated"}`))
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("create task: %d %s", status, d)
	}
	var task struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(d, &task); err != nil {
		t.Fatalf("task body: %v", err)
	}
	status, d = e.do(t, "POST", "/api/v1/boards/"+bk+"/tasks/"+task.Key+"/done", itHeaders("op"),
		[]byte(`{"note":"shipped"}`))
	wantEnv(t, status, d, http.StatusConflict, model.CodeGateFailed)
}

// putAutoMerge is one PUT /boards/{key}/automerge with the given
// headers (M13, LIA-577).
func putAutoMerge(t *testing.T, e *itEnv, key string, maxFiles, maxLines int, headers map[string]string) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"max_files": maxFiles, "max_lines": maxLines})
	if err != nil {
		t.Fatalf("marshal bounds: %v", err)
	}
	return e.do(t, "PUT", "/api/v1/boards/"+key+"/automerge", headers, body)
}

// putStaleWindow is one PUT /boards/{key}/stale-window with the given
// headers (roster hygiene).
func putStaleWindow(t *testing.T, e *itEnv, key string, seconds int, headers map[string]string) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"seconds": seconds})
	if err != nil {
		t.Fatalf("marshal window: %v", err)
	}
	return e.do(t, "PUT", "/api/v1/boards/"+key+"/stale-window", headers, body)
}

// The board's stale window is a reading law: the operator class writes
// it (the window lands on the board row, live — the next who read uses
// it); the agent class is refused with FORBIDDEN before any write; a
// negative value is a client error.
func TestSetStaleWindowCallerClass(t *testing.T) {
	e := newItEnv(t)
	const bk = "stalewin"
	makeGateBoard(t, e, bk)

	// Agent class (personal token): refused — 403 FORBIDDEN — and the
	// board carries no window.
	agentTok := issueToken(t, e, "worker")
	agentHdr := map[string]string{"Authorization": "Bearer " + agentTok, "X-Agent": "worker"}
	status, data := putStaleWindow(t, e, bk, 86400, agentHdr)
	wantEnv(t, status, data, http.StatusForbidden, model.CodeForbidden)

	var got model.Board
	if st, db := e.do(t, "GET", "/api/v1/boards/"+bk, itHeaders("worker"), nil); st != http.StatusOK {
		t.Fatalf("read board: %d %s", st, db)
	} else if err := json.Unmarshal(db, &got); err != nil {
		t.Fatalf("board body: %v", err)
	}
	if got.StaleWindow != 0 {
		t.Fatalf("refused write left a window on the board: %+v", got)
	}

	// Operator class (shared token): the write lands, and the board
	// JSON carries the window.
	status, data = putStaleWindow(t, e, bk, 86400, itHeaders("op"))
	if status != http.StatusOK {
		t.Fatalf("operator window write: %d %s", status, data)
	}
	got = model.Board{}
	if st, db := e.do(t, "GET", "/api/v1/boards/"+bk, itHeaders("op"), nil); st != http.StatusOK {
		t.Fatalf("read board: %d %s", st, db)
	} else if err := json.Unmarshal(db, &got); err != nil {
		t.Fatalf("board body: %v", err)
	}
	if got.StaleWindow != 86400 {
		t.Fatalf("operator write did not land: %+v", got)
	}

	// 0 clears it back to the inheritance (omitted from the JSON).
	status, data = putStaleWindow(t, e, bk, 0, itHeaders("op"))
	if status != http.StatusOK {
		t.Fatalf("operator clear: %d %s", status, data)
	}
	got = model.Board{}
	if st, db := e.do(t, "GET", "/api/v1/boards/"+bk, itHeaders("op"), nil); st != http.StatusOK {
		t.Fatalf("read board: %d %s", st, db)
	} else if err := json.Unmarshal(db, &got); err != nil {
		t.Fatalf("board body: %v", err)
	}
	if got.StaleWindow != 0 {
		t.Fatalf("clear did not reset: %+v", got)
	}

	// A negative value is a client error (BAD_REQUEST), not a write.
	status, data = putStaleWindow(t, e, bk, -1, itHeaders("op"))
	wantEnv(t, status, data, http.StatusBadRequest, model.CodeBadRequest)
}

// putGitHubRepo is one PUT /boards/{key}/github-repo with the given
// headers (LIA-1034).
func putGitHubRepo(t *testing.T, e *itEnv, key, repo string, headers map[string]string) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"repo": repo})
	if err != nil {
		t.Fatalf("marshal repo: %v", err)
	}
	return e.do(t, "PUT", "/api/v1/boards/"+key+"/github-repo", headers, body)
}

// The board's GitHub repo binding is an observation law: the operator
// class writes it (the binding lands on the board row, live — the next
// poller sweep reads it); the agent class is refused with FORBIDDEN
// before any write; a malformed shape is a client error.
func TestSetGitHubRepoCallerClass(t *testing.T) {
	e := newItEnv(t)
	const bk = "ghrepo"
	makeGateBoard(t, e, bk)

	// Agent class (personal token): refused — 403 FORBIDDEN — and the
	// board carries no binding.
	agentTok := issueToken(t, e, "worker")
	agentHdr := map[string]string{"Authorization": "Bearer " + agentTok, "X-Agent": "worker"}
	status, data := putGitHubRepo(t, e, bk, "acme/widgets", agentHdr)
	wantEnv(t, status, data, http.StatusForbidden, model.CodeForbidden)

	var got model.Board
	if st, db := e.do(t, "GET", "/api/v1/boards/"+bk, itHeaders("worker"), nil); st != http.StatusOK {
		t.Fatalf("read board: %d %s", st, db)
	} else if err := json.Unmarshal(db, &got); err != nil {
		t.Fatalf("board body: %v", err)
	}
	if got.GitHubRepo != "" {
		t.Fatalf("refused write left a binding on the board: %+v", got)
	}

	// Operator class (shared token): the write lands, and the board
	// JSON carries the binding.
	status, data = putGitHubRepo(t, e, bk, "acme/widgets", itHeaders("op"))
	if status != http.StatusOK {
		t.Fatalf("operator binding write: %d %s", status, data)
	}
	got = model.Board{}
	if st, db := e.do(t, "GET", "/api/v1/boards/"+bk, itHeaders("op"), nil); st != http.StatusOK {
		t.Fatalf("read board: %d %s", st, db)
	} else if err := json.Unmarshal(db, &got); err != nil {
		t.Fatalf("board body: %v", err)
	}
	if got.GitHubRepo != "acme/widgets" {
		t.Fatalf("operator write did not land: %+v", got)
	}

	// "" clears it back to unset (omitted from the JSON).
	status, data = putGitHubRepo(t, e, bk, "", itHeaders("op"))
	if status != http.StatusOK {
		t.Fatalf("operator clear: %d %s", status, data)
	}
	got = model.Board{}
	if st, db := e.do(t, "GET", "/api/v1/boards/"+bk, itHeaders("op"), nil); st != http.StatusOK {
		t.Fatalf("read board: %d %s", st, db)
	} else if err := json.Unmarshal(db, &got); err != nil {
		t.Fatalf("board body: %v", err)
	}
	if got.GitHubRepo != "" {
		t.Fatalf("clear did not reset: %+v", got)
	}

	// A malformed shape is a client error (BAD_REQUEST), not a write.
	status, data = putGitHubRepo(t, e, bk, "https://github.com/acme/widgets", itHeaders("op"))
	wantEnv(t, status, data, http.StatusBadRequest, model.CodeBadRequest)
}

// The board's auto-merge bounds are a gate decision: the operator
// class writes them (the bound lands on the board row); the agent
// class is refused with FORBIDDEN before any write. The write is
// live — no restart between the write and the gate's read.
func TestSetAutoMergeBoundsCallerClass(t *testing.T) {
	e := newItEnv(t)
	const bk = "bounds"
	makeGateBoard(t, e, bk)

	// Agent class (personal token): refused — 403 FORBIDDEN — and the
	// board carries no override.
	agentTok := issueToken(t, e, "worker")
	agentHdr := map[string]string{"Authorization": "Bearer " + agentTok, "X-Agent": "worker"}
	status, data := putAutoMerge(t, e, bk, 12, 500, agentHdr)
	wantEnv(t, status, data, http.StatusForbidden, model.CodeForbidden)

	var got model.Board
	if st, db := e.do(t, "GET", "/api/v1/boards/"+bk, itHeaders("worker"), nil); st != http.StatusOK {
		t.Fatalf("read board: %d %s", st, db)
	} else if err := json.Unmarshal(db, &got); err != nil {
		t.Fatalf("board body: %v", err)
	}
	if got.AutoMergeMaxFiles != 0 || got.AutoMergeMaxLines != 0 {
		t.Fatalf("refused write left an override on the board: %+v", got)
	}

	// Operator class (shared token): the write lands, and the board
	// JSON carries the override (omitted again once cleared).
	status, data = putAutoMerge(t, e, bk, 12, 500, itHeaders("op"))
	if status != http.StatusOK {
		t.Fatalf("operator bounds write: %d %s", status, data)
	}
	got = model.Board{}
	if st, db := e.do(t, "GET", "/api/v1/boards/"+bk, itHeaders("op"), nil); st != http.StatusOK {
		t.Fatalf("read board: %d %s", st, db)
	} else if err := json.Unmarshal(db, &got); err != nil {
		t.Fatalf("board body: %v", err)
	}
	if got.AutoMergeMaxFiles != 12 || got.AutoMergeMaxLines != 500 {
		t.Fatalf("operator write did not land: %+v", got)
	}

	// A negative value is a client error (BAD_REQUEST), not a write.
	status, data = putAutoMerge(t, e, bk, -1, 0, itHeaders("op"))
	wantEnv(t, status, data, http.StatusBadRequest, model.CodeBadRequest)
}
