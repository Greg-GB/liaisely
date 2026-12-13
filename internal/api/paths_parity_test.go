// SPDX-License-Identifier: AGPL-3.0-only

// paths_parity_test.go — the declared-scope field (M11, LIA-127,
// docs/llm-surfaces.md §2 fear 3) on the REST and MCP faces:
// "readable on every face", pinned as byte parity.
//
// The faces render the same model types through the same canonical
// encoder, so the bytes must agree: a task created with a scope
// declaration is read back with the declaration, on both faces, the
// same bytes — success and error alike (both faces render the same
// canonical error envelope). The MCP face wraps mutation results in
// the {"task"} envelope (its wire law); the task bytes inside it are
// the REST bytes. The MCP task_get returns the context PACK (task +
// comments + activity + pr_facts); the task bytes are compared as the
// pack's raw `task` member (json.RawMessage keeps the exact bytes — no
// re-encoding).
package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// TestMCPHTTPPathsParity — the paths field, byte for byte, both faces.
func TestMCPHTTPPathsParity(t *testing.T) {
	e := newMCPEnv(t)
	const board = "spath"
	globs := []string{"internal/logic/*.go", "docs/llm-surfaces.md"}

	restGet := func(path string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, e.ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+mcpToken)
		req.Header.Set("X-Agent", "spath-seed")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, []byte(strings.TrimSuffix(string(raw), "\n"))
	}
	restPost := func(path string, body any) (int, []byte) {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, e.ts.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+mcpToken)
		req.Header.Set("X-Agent", "spath-seed")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, []byte(strings.TrimSuffix(string(raw), "\n"))
	}
	mcpText := func(id any, name string, args map[string]any) (bool, string) {
		t.Helper()
		res := e.mcpCall(t, id, "tools/call", map[string]any{"name": name, "arguments": args})
		isc, _ := res["isError"].(bool)
		return isc, resultText(t, name, res)
	}

	st, body := restPost("/api/v1/boards", map[string]any{"name": "SPath", "key": board})
	if st != http.StatusCreated {
		t.Fatalf("board: %d\n%s", st, body)
	}

	// 1. REST create with the declaration → 201, and the declaration is
	// in the created-task bytes (the field rides the face).
	st, restCreate := restPost("/api/v1/boards/"+board+"/tasks", map[string]any{
		"title": "paths via REST", "paths": globs,
	})
	if st != http.StatusCreated {
		t.Fatalf("REST create: %d\n%s", st, restCreate)
	}
	var created struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(restCreate, &created); err != nil || created.Key == "" {
		t.Fatalf("REST create: no key in %s", restCreate)
	}
	for _, g := range globs {
		if !strings.Contains(string(restCreate), g) {
			t.Fatalf("REST create bytes miss glob %q: %s", g, restCreate)
		}
	}

	// 2. MCP read of the same task: the pack's raw `task` bytes are the
	// REST bytes, byte for byte (both faces, the same task, the
	// declaration intact).
	isc, packText := mcpText(10, "task_get", map[string]any{"board": board, "key": created.Key})
	if isc {
		t.Fatalf("MCP task_get: error result: %s", packText)
	}
	var pack struct {
		Task json.RawMessage `json:"task"`
	}
	if err := json.Unmarshal([]byte(packText), &pack); err != nil {
		t.Fatalf("MCP task_get: pack is not JSON: %v\n%s", err, packText)
	}
	if !bytes.Equal(pack.Task, restCreate) {
		t.Fatalf("read into the pack's task member: bytes differ\nREST create: %s\nMCP task:    %s", restCreate, pack.Task)
	}

	// 3. MCP create with the declaration → the created-task bytes are
	// the REST read bytes, byte for byte (create face parity too).
	isc, mcpCreate := mcpText(11, "task_create", map[string]any{
		"board": board, "title": "paths via MCP", "paths": globs,
	})
	if isc {
		t.Fatalf("MCP task_create: error result: %s", mcpCreate)
	}
	// The MCP face wraps the mutation result in the {"task"} envelope;
	// the task bytes inside it are the REST bytes (face parity is on the
	// task object — the envelope is the MCP face's wire law).
	var mcpEnv struct {
		Task json.RawMessage `json:"task"`
	}
	if err := json.Unmarshal([]byte(mcpCreate), &mcpEnv); err != nil || len(mcpEnv.Task) == 0 {
		t.Fatalf("MCP task_create: not the {task} envelope: %v\n%s", err, mcpCreate)
	}
	var mcpCreated struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(mcpEnv.Task, &mcpCreated); err != nil || mcpCreated.Key == "" {
		t.Fatalf("MCP task_create: no key in %s", mcpCreate)
	}
	st, restRead := restGet("/api/v1/boards/" + board + "/tasks/" + mcpCreated.Key)
	if st != http.StatusOK {
		t.Fatalf("REST read: %d\n%s", st, restRead)
	}
	if !bytes.Equal(restRead, mcpEnv.Task) {
		t.Fatalf("create-face bytes differ\nREST read: %s\nMCP task:  %s", restRead, mcpEnv.Task)
	}

	// 4. Error parity: the protected trio is in no task's scope — the
	// write-time refusal is the same canonical envelope on both faces.
	st, restErr := restPost("/api/v1/boards/"+board+"/tasks", map[string]any{
		"title": "trio glob", "paths": []string{"go.mod"},
	})
	if st != http.StatusBadRequest {
		t.Fatalf("REST trio create: %d\n%s", st, restErr)
	}
	isc, mcpErr := mcpText(12, "task_create", map[string]any{
		"board": board, "title": "trio glob", "paths": []string{"go.mod"},
	})
	if !isc {
		t.Fatalf("MCP trio create: not an error result: %s", mcpErr)
	}
	if string(restErr) != mcpErr {
		t.Fatalf("trio-refusal envelope bytes differ\nREST: %s\nMCP:  %s", restErr, mcpErr)
	}
	if !strings.Contains(mcpErr, model.CodeBadRequest) {
		t.Fatalf("trio refusal is not the canonical BAD_REQUEST: %s", mcpErr)
	}
}
