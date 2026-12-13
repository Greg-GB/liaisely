// SPDX-License-Identifier: AGPL-3.0-only

// wake_parity_test.go — the wake payload's two-face parity (docs/
// dispatcher-engagement.md §6, LIA-756): the MCP event_wait and the REST
// GET /api/v1/events long-poll return the SAME composition — for each
// engagement event in the batch, the briefing pack composed for the
// named target, keyed by the event's seq. The attachment is the
// engine's (internal/logic/wake.go), so the parity is structural; this
// test pins it on the wire: one server, one event stream, both faces.
//
// The companion test pins the §6 floor on the REST face: an event
// whose row is gone is always delivered (the durable log), raw — the
// payload degrades, the delivery never is.

package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// itMCPPost sends ONE raw JSON-RPC frame to the itEnv server's /mcp
// face (the same stateless wire the mcpEnv harness drives) and returns
// the response body.
func itMCPPost(t *testing.T, e *itEnv, payload map[string]any) []byte {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, e.ts.URL+"/mcp", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+itToken)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST /mcp: status %d, body: %s", res.StatusCode, raw)
	}
	return raw
}

// itMCPResultText decodes a tools/call frame to its first content
// text (the tool's JSON result).
func itMCPResultText(t *testing.T, method string, raw []byte) string {
	t.Helper()
	var frame struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatalf("%s: frame is not JSON: %v\n%s", method, err, raw)
	}
	if len(frame.Result.Content) == 0 {
		t.Fatalf("%s: result carries no content: %s", method, raw)
	}
	return frame.Result.Content[0].Text
}

// wakeBoardAndTask creates a board, one task on it, and one mention
// (a1 @ c1 — the engagement: rule 3) — the shared setup of the wake
// payload's face tests.
func wakeBoardAndTask(t *testing.T, e *itEnv) (string, string) {
	t.Helper()
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "Wake parity"}))
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}
	var board model.Board
	if err := json.Unmarshal(data, &board); err != nil {
		t.Fatalf("board is not JSON: %v", err)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks", itHeaders(itAgent),
		jsonBody(t, map[string]any{"title": "the wake row"}))
	if st != http.StatusCreated {
		t.Fatalf("create task: %d %s", st, data)
	}
	var task model.Task
	if err := json.Unmarshal(data, &task); err != nil {
		t.Fatalf("task is not JSON: %v", err)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key+"/comments", itHeaders(itAgent),
		jsonBody(t, map[string]any{"body": "please look", "at": "c1"}))
	if st != http.StatusCreated {
		t.Fatalf("mention comment: %d %s", st, data)
	}
	return board.Key, task.Key
}

// TestWakeTwoFaceParity — the §6 parity pin: the MCP event_wait and
// the REST long-poll return the same wake payload for the same event
// stream.
func TestWakeTwoFaceParity(t *testing.T) {
	e := newItEnv(t)
	board, taskKey := wakeBoardAndTask(t, e)

	// Face 1: the REST long-poll (snapshot mode: timeout=0, the same
	// contract as the wait).
	st, data := e.do(t, "GET", "/api/v1/events?board="+board+"&since=0&timeout=0", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("REST events: %d %s", st, data)
	}
	var rest model.EventsPage
	if err := json.Unmarshal(data, &rest); err != nil {
		t.Fatalf("REST page is not JSON: %v\n%s", err, data)
	}

	// Face 2: the MCP event_wait (the same read, the tool's wire).
	raw := itMCPPost(t, e, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name": "event_wait",
			"arguments": map[string]any{
				"board": board, "since": 0, "timeout_s": 0,
			},
		},
	})
	text := itMCPResultText(t, "event_wait", raw)
	var mcp model.EventsPage
	if err := json.Unmarshal([]byte(text), &mcp); err != nil {
		t.Fatalf("MCP page is not JSON: %v\n%s", err, text)
	}

	// The engagement's payload is present on both faces...
	if len(rest.Wakes) == 0 {
		t.Fatalf("REST face: the mention must carry a wake payload: %s", data)
	}
	if len(mcp.Wakes) == 0 {
		t.Fatalf("MCP face: the mention must carry a wake payload: %s", text)
	}
	// ...and the two faces return the SAME composition, byte for byte.
	jr, _ := json.Marshal(rest.Wakes)
	jm, _ := json.Marshal(mcp.Wakes)
	if !bytes.Equal(jr, jm) {
		t.Fatalf("the faces disagree on the wake payload:\nREST: %s\nMCP:  %s", jr, jm)
	}
	// ...composed for the mentioned agent, on the row, with the
	// triggering event as the reason.
	for _, pack := range rest.Wakes {
		if pack.Target != "c1" {
			t.Fatalf("the payload targets %q, want the mentioned agent c1", pack.Target)
		}
		if pack.Task == nil || pack.Task.Key != taskKey {
			t.Fatalf("the payload is on the wrong row: %+v", pack.Task)
		}
		if pack.Reason == nil || pack.Reason.Kind != model.EventMentioned {
			t.Fatalf("the payload carries no reason: %+v", pack.Reason)
		}
	}
}

// TestWakeFaceDegrade — the §6 floor on the wire: the events whose row
// is gone are always delivered (the durable log outlives the row); the
// payload degrades — it is absent, the delivery is not.
func TestWakeFaceDegrade(t *testing.T) {
	e := newItEnv(t)
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "Wake degrade"}))
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}
	var board model.Board
	if err := json.Unmarshal(data, &board); err != nil {
		t.Fatalf("board is not JSON: %v", err)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks", itHeaders(itAgent),
		jsonBody(t, map[string]any{"title": "the gone row"}))
	if st != http.StatusCreated {
		t.Fatalf("create task: %d %s", st, data)
	}
	var task model.Task
	if err := json.Unmarshal(data, &task); err != nil {
		t.Fatalf("task is not JSON: %v", err)
	}
	// The engagement: a1 claims, a1 mentions c1 (wake-targeted), a1
	// closes the row (self-wake: no payload), the row is deleted.
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key, itHeaders(itAgent),
		jsonBody(t, map[string]any{"status": "ready", "version": task.Version}))
	if st != http.StatusOK {
		t.Fatalf("move to ready: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key+"/claim", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("claim: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key+"/comments", itHeaders(itAgent),
		jsonBody(t, map[string]any{"body": "please look", "at": "c1"}))
	if st != http.StatusCreated {
		t.Fatalf("mention comment: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key+"/done", itHeaders(itAgent),
		jsonBody(t, map[string]any{"note": "shipped"}))
	if st != http.StatusOK {
		t.Fatalf("done: %d %s", st, data)
	}
	// The terminal row is deletable; the events table is the durable
	// log and survives the cascade.
	st, data = e.do(t, "DELETE", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key, itHeaders(itAgent), nil)
	if st != http.StatusNoContent {
		t.Fatalf("delete the terminal row: %d %s", st, data)
	}

	st, data = e.do(t, "GET", "/api/v1/events?board="+board.Key+"&since=0&timeout=0", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("REST events: %d %s", st, data)
	}
	var page model.EventsPage
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("page is not JSON: %v\n%s", err, data)
	}
	// Degrade, never silence: the mention event is delivered...
	found := false
	for i := range page.Items {
		if page.Items[i].Kind == model.EventMentioned {
			found = true
		}
	}
	if !found {
		t.Fatalf("the mention event must survive the row's deletion: %s", data)
	}
	// ...with no payload: nothing composes for a gone row.
	if page.Wakes != nil {
		t.Fatalf("no payload composes for a gone row; the wakes map should be absent: %s", data)
	}
}
