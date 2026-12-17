// SPDX-License-Identifier: AGPL-3.0-only

// mcp_http_test.go — the streamable-HTTP MCP surface (/mcp).
//
// I6 (internal/mcp/stdio_test.go) covers the stdio host through a real
// go-sdk client. /mcp serves the SAME Host behind the streamable-HTTP
// transport (stateless, plain-JSON responses — see Host.HTTPHandler) plus
// the token-auth wrapper; before this file nothing exercised that wire, so
// a regression in the mount, the auth, or the transport options (flipping
// to SSE, or to stateful sessions) would have broken the HTTP face with
// every test still green. These tests pin the wire contract:
//
//   - token auth in front of the protocol: no/wrong token → 401, never a
//     JSON-RPC reply
//   - plain-JSON responses (JSONResponse mode — never SSE)
//   - statelessness: independent POSTs, no session header in or out
//   - the surface: initialize identity, tools/list = the exact tool list
//   - identity from the host default (no X-Agent, no agent param)
//   - the §18.2 error convention: IsError result + canonical envelope
//   - strict argument validation: unknown params rejected before the
//     handler runs
package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

const mcpToken = "mcp-surface-token"

// mcpEnv is a live board server on a fresh database. Agent is the MCP
// host's default identity (the /mcp face has no X-Agent of its own).
type mcpEnv struct {
	ts *httptest.Server
}

func newMCPEnv(t *testing.T) *mcpEnv {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "mcp.db")
	srv, err := api.New(api.Config{
		Database: dbPath,
		Listen:   "127.0.0.1:0", // not dialed: Handler() is served by httptest
		Token:    mcpToken,
		Version:  "mcp-test",
		Agent:    "mcp-agent",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Errorf("close server: %v", err)
		}
	})
	return &mcpEnv{ts: ts}
}

// mcpPost sends ONE raw JSON-RPC frame to /mcp and returns the status,
// the response Content-Type, the Mcp-Session-Id header ("" when absent),
// and the body. No Mcp-Session-Id is sent: the surface is stateless, so
// every POST stands on its own.
func (e *mcpEnv) mcpPost(t *testing.T, auth string, payload map[string]any) (int, string, string, []byte) {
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
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return res.StatusCode, res.Header.Get("Content-Type"), res.Header.Get("Mcp-Session-Id"), raw
}

// mcpCall is mcpPost + decode for the happy path: 200, plain JSON (never
// SSE), no session header (never stateful), no JSON-RPC error. Returns the
// result object.
func (e *mcpEnv) mcpCall(t *testing.T, id any, method string, params map[string]any) map[string]any {
	t.Helper()
	status, ct, sess, raw := e.mcpPost(t, "Bearer "+mcpToken, map[string]any{
		"jsonrpc": "2.0", "id": id, "method": method, "params": params,
	})
	if status != http.StatusOK {
		t.Fatalf("%s: status %d, want 200\nbody: %s", method, status, raw)
	}
	if !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("%s: Content-Type %q — JSONResponse mode must answer plain JSON, not SSE", method, ct)
	}
	if sess != "" {
		t.Fatalf("%s: stateless mode must not set Mcp-Session-Id (got %q)", method, sess)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: reply is not a plain JSON-RPC object: %v\n%s", method, err, raw)
	}
	if out["error"] != nil {
		t.Fatalf("%s: JSON-RPC error: %v", method, out["error"])
	}
	res, _ := out["result"].(map[string]any)
	return res
}

// resultText returns the first content text of a tools/call result,
// failing the test when the result is missing or has no content.
func resultText(t *testing.T, method string, res map[string]any) string {
	t.Helper()
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("%s: result carries no content: %v", method, res)
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	return text
}

// TestMCPHTTPRequiresToken — the auth gate is in front of the protocol:
// no token (or a wrong one) gets a 401, never a JSON-RPC reply.
func TestMCPHTTPRequiresToken(t *testing.T) {
	e := newMCPEnv(t)
	init := map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "probe", "version": "0"},
		},
	}
	for _, auth := range []string{"", "Bearer wrong-token"} {
		status, _, _, raw := e.mcpPost(t, auth, init)
		if status != http.StatusUnauthorized {
			t.Fatalf("auth %q: status %d, want 401\nbody: %s", auth, status, raw)
		}
		var rpc map[string]any
		if json.Unmarshal(raw, &rpc) == nil && rpc["result"] != nil {
			t.Fatalf("auth %q: got a JSON-RPC success reply without a valid token", auth)
		}
	}
}

// TestMCPHTTPStatelessRoundTrip — the protocol surface over independent
// POSTs (no session header at all): the identity, the 20-tool list, and
// that every reply is plain JSON.
func TestMCPHTTPStatelessRoundTrip(t *testing.T) {
	e := newMCPEnv(t)

	// initialize — the server identity.
	res := e.mcpCall(t, 1, "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "probe", "version": "0"},
	})
	si, _ := res["serverInfo"].(map[string]any)
	if si["name"] != "liaisely" {
		t.Fatalf("initialize: serverInfo = %v, want name \"liaisely\"", si)
	}

	// tools/list — the full 37-tool surface, exact names.
	res = e.mcpCall(t, 2, "tools/list", map[string]any{})
	tools, _ := res["tools"].([]any)
	var names []string
	for _, tt := range tools {
		names = append(names, tt.(map[string]any)["name"].(string))
	}
	sort.Strings(names)
	want := []string{"ask", "attention", "board_export", "board_list", "board_stats",
		"board_workflow",
		"doc_create", "doc_delete", "doc_get", "doc_list", "doc_search", "doc_transfer", "doc_update",
		"event_wait", "health", "note_get", "note_list", "summary", "task_approve", "task_brief", "task_claim", "task_comment", "task_comments",
		"task_create", "task_done", "task_get", "task_handover", "task_list",
		"task_move", "task_patch", "task_pr_report", "task_reject", "task_release", "task_search",
		"task_subtree_move", "task_unblock", "who"}
	if len(names) != len(want) {
		t.Fatalf("tools/list: %d tools, want the 37-tool surface: %v", len(names), names)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("tools/list: tool %d = %q, want %q (all: %v)", i, names[i], want[i], names)
		}
	}
}

// TestMCPHTTPCommentsParity — task_comments is the REST comments page:
// the same bytes for the same page parameters (M11, LIA-123). The stdio
// test (I6) pins the local-mode round-trip; this pins the remote mode:
// one server, both faces, the page compared byte for byte — success and
// error alike (both faces render the same model types through the same
// canonical encoder).
func TestMCPHTTPCommentsParity(t *testing.T) {
	e := newMCPEnv(t)
	const board = "parity"

	// restGet/ restPost: one raw REST call each, returning the body bytes
	// with the encoder's trailing newline stripped (the MCP text carries
	// no newline either — that is the byte compared).
	restGet := func(path string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, e.ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+mcpToken)
		req.Header.Set("X-Agent", "parity-seed")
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
		req.Header.Set("X-Agent", "parity-seed")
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

	// Seed the thread fixture through the REST face: the board, the task,
	// three comments (the REST face is the page law under test).
	st, body := restPost("/api/v1/boards", map[string]any{"name": "Parity", "key": board})
	if st != http.StatusCreated {
		t.Fatalf("board: %d\n%s", st, body)
	}
	st, body = restPost("/api/v1/boards/"+board+"/tasks", map[string]any{"title": "Parity thread"})
	if st != http.StatusCreated {
		t.Fatalf("task: %d\n%s", st, body)
	}
	var task struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(body, &task); err != nil || task.Key == "" {
		t.Fatalf("task key: %v\n%s", err, body)
	}
	for i, c := range []string{"first", "second", "third"} {
		st, body = restPost("/api/v1/boards/"+board+"/tasks/"+task.Key+"/comments", map[string]any{"body": c})
		if st != http.StatusCreated {
			t.Fatalf("comment %d: %d\n%s", i, st, body)
		}
	}

	// Byte parity, page by page: same parameters, both faces, identical
	// bytes (newest-first order, the limit/cursor law, the next_cursor
	// presence — all inside the compared bytes).
	pages := []struct {
		rest string
		args map[string]any
	}{
		{"/api/v1/boards/" + board + "/tasks/" + task.Key + "/comments", map[string]any{"board": board, "key": task.Key}},
		{"/api/v1/boards/" + board + "/tasks/" + task.Key + "/comments?limit=2", map[string]any{"board": board, "key": task.Key, "limit": 2}},
		{"/api/v1/boards/" + board + "/tasks/" + task.Key + "/comments?limit=2&cursor=2", map[string]any{"board": board, "key": task.Key, "limit": 2, "cursor": "2"}},
	}
	for i, p := range pages {
		st, restBytes := restGet(p.rest)
		if st != http.StatusOK {
			t.Fatalf("REST page %d: %d\n%s", i, st, restBytes)
		}
		isc, mcpBytes := mcpText(10+i, "task_comments", p.args)
		if isc {
			t.Fatalf("MCP page %d: error result: %s", i, mcpBytes)
		}
		if string(restBytes) != mcpBytes {
			t.Fatalf("page %d: bytes differ\nREST: %s\nMCP:  %s", i, restBytes, mcpBytes)
		}
	}

	// Error parity: the unknown key is the same NOT_FOUND envelope on
	// both faces (REST 404 body == the MCP error text).
	st, restErr := restGet("/api/v1/boards/" + board + "/tasks/NOPE-1/comments")
	if st != http.StatusNotFound {
		t.Fatalf("REST unknown key: %d\n%s", st, restErr)
	}
	isc, mcpErr := mcpText(13, "task_comments", map[string]any{"board": board, "key": "NOPE-1"})
	if !isc {
		t.Fatalf("MCP unknown key: not an error result: %s", mcpErr)
	}
	if string(restErr) != mcpErr {
		t.Fatalf("unknown-key envelope bytes differ\nREST: %s\nMCP:  %s", restErr, mcpErr)
	}
	isc, mcpErr = mcpText(14, "task_comments", map[string]any{"board": board, "key": task.Key, "cursor": "-1"})
	if !isc || !strings.Contains(mcpErr, model.CodeBadRequest) {
		t.Fatalf("negative cursor: %v %s", isc, mcpErr)
	}
}

// TestMCPHTTPHostIdentity — /mcp resolves the acting identity per call
// (tool param > X-Agent > host default). With neither a param nor a
// header, the host default from the server config must act — and its
// first mutation must show up alive in the roster.
func TestMCPHTTPHostIdentity(t *testing.T) {
	e := newMCPEnv(t)

	// Seed one board through the REST face as a DIFFERENT agent, so the
	// roster below starts without the MCP host identity.
	body, _ := json.Marshal(map[string]any{"name": "Surface Board"})
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/api/v1/boards", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+mcpToken)
	req.Header.Set("X-Agent", "seed-agent")
	seedRes, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("seed board: %v", err)
	}
	seedRes.Body.Close()
	if seedRes.StatusCode != http.StatusCreated {
		t.Fatalf("seed board: status %d, want 201", seedRes.StatusCode)
	}

	// Roster before any /mcp call: the seed agent only.
	res := e.mcpCall(t, 3, "tools/call", map[string]any{"name": "who", "arguments": map[string]any{}})
	roster := parseRoster(t, resultText(t, "who", res))
	if alive, ok := roster["mcp-agent"]; ok && alive {
		t.Fatalf("who before any /mcp call: mcp-agent is already alive, roster = %v", roster)
	}

	// A task_create over /mcp with NO identity anywhere (no X-Agent
	// header, no agent param): the host default must act and touch the
	// board.
	res = e.mcpCall(t, 4, "tools/call", map[string]any{
		"name":      "task_create",
		"arguments": map[string]any{"title": "Pin the host identity"},
	})
	var created struct {
		Task struct {
			Key string `json:"key"`
		} `json:"task"`
	}
	createdText := resultText(t, "task_create", res)
	if err := json.Unmarshal([]byte(createdText), &created); err != nil || created.Task.Key == "" {
		t.Fatalf("task_create: no created task key in %q", createdText)
	}

	// Roster after: the host identity is alive.
	res = e.mcpCall(t, 5, "tools/call", map[string]any{"name": "who", "arguments": map[string]any{}})
	roster = parseRoster(t, resultText(t, "who", res))
	if !roster["mcp-agent"] {
		t.Fatalf("who after the host-default task_create: mcp-agent must be alive, roster = %v", roster)
	}
}

// parseRoster decodes the who tool's roster JSON into name → alive.
func parseRoster(t *testing.T, text string) map[string]bool {
	t.Helper()
	var page struct {
		Items []struct {
			Name  string `json:"name"`
			Alive bool   `json:"alive"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(text), &page); err != nil {
		t.Fatalf("who: roster is not JSON: %v\n%s", err, text)
	}
	out := make(map[string]bool, len(page.Items))
	for _, a := range page.Items {
		out[a.Name] = a.Alive
	}
	return out
}

// TestMCPHTTPErrorConvention — a refused tool call answers HTTP 200 with
// an IsError result carrying the canonical §18.2 envelope as text (the
// same convention as the REST face and the stdio host).
func TestMCPHTTPErrorConvention(t *testing.T) {
	e := newMCPEnv(t)
	res := e.mcpCall(t, 1, "tools/call", map[string]any{
		"name": "task_move",
		"arguments": map[string]any{
			"board": "nope",
			"key":   "X-1",
			"to":    "ready",
		},
	})
	if res["isError"] != true {
		t.Fatalf("task_move on a missing board: want an IsError result, got %v", res)
	}
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	text := resultText(t, "task_move", res)
	if err := json.Unmarshal([]byte(text), &env); err != nil {
		t.Fatalf("error result text is not the canonical envelope: %v\n%s", err, text)
	}
	if env.Error.Code != "NOT_FOUND" || !strings.Contains(env.Error.Message, "board nope not found") {
		t.Fatalf("envelope = %+v, want NOT_FOUND / \"board nope not found\"", env.Error)
	}
}

// TestMCPHTTPStrictArguments — the input schemas bind: a tool that takes
// no arguments rejects an unknown param BEFORE the handler runs (the
// identity comes from auth/host config, never from a param).
func TestMCPHTTPStrictArguments(t *testing.T) {
	e := newMCPEnv(t)
	res := e.mcpCall(t, 1, "tools/call", map[string]any{
		"name":      "who",
		"arguments": map[string]any{"agent": "imposter"},
	})
	if res["isError"] != true {
		t.Fatalf("who with an unknown param: want an IsError result, got %v", res)
	}
	if text := resultText(t, "who", res); !strings.Contains(text, "unexpected additional properties") {
		t.Fatalf("validation error text = %q, want the schema rejection", text)
	}
}

// ---- locked identity on the MCP face (LIA-160) ---------------------------

// newMCPLockedEnv is a strict-tokens server: the shared token is admin
// surface only, work needs a per-agent (locked) token (M11 D1). LIA-160's
// test bed: the locked identity must outrank the MCP tool param `agent`.
func newMCPLockedEnv(t *testing.T) *mcpEnv {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "locked-mcp.db")
	srv, err := api.New(api.Config{
		Database:     dbPath,
		Listen:       "127.0.0.1:0",
		Token:        mcpToken,
		StrictTokens: true,
		Version:      "mcp-test",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Errorf("close server: %v", err)
		}
	})
	return &mcpEnv{ts: ts}
}

// restAs drives one REST call with an explicit bearer and optional
// X-Agent, returning status and body.
func (e *mcpEnv) restAs(t *testing.T, method, path, bearer, agent, body string) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	if agent != "" {
		req.Header.Set("X-Agent", agent)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, raw
}

// mcpPostAs sends one JSON-RPC frame with an explicit bearer and optional
// X-Agent.
func (e *mcpEnv) mcpPostAs(t *testing.T, bearer, agent string, payload map[string]any) (int, []byte) {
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
	req.Header.Set("Authorization", "Bearer "+bearer)
	if agent != "" {
		req.Header.Set("X-Agent", agent)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, raw
}

// callTask runs one task_* MCP tool call and decodes the task from the
// canonical JSON text content.
func (e *mcpEnv) callTask(t *testing.T, bearer, agent, tool string, args map[string]any) map[string]any {
	t.Helper()
	status, raw := e.mcpPostAs(t, bearer, agent, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	})
	if status != http.StatusOK {
		t.Fatalf("%s: status %d\n%s", tool, status, raw)
	}
	var rpc map[string]any
	if err := json.Unmarshal(raw, &rpc); err != nil {
		t.Fatalf("%s: reply not JSON: %v\n%s", tool, err, raw)
	}
	res, _ := rpc["result"].(map[string]any)
	if res == nil {
		t.Fatalf("%s: no result: %s", tool, raw)
	}
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("%s: no content: %v", tool, res)
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	var task map[string]any
	if err := json.Unmarshal([]byte(text), &task); err != nil {
		t.Fatalf("%s: content is not a task: %v\n%s", tool, err, text)
	}
	return task
}

// TestMCPLockedIdentityBeatsAgentParam pins both directions of LIA-160.
// The hole: a caller holding worker's per-agent token passed
// agent="victim" as the tool param on /mcp and the engine stamped the
// victim. Now the lock outranks the tool param (locked callers cannot
// name a different agent) while the shared, unlocked caller keeps param
// authority (admin/on-behalf flows). Pinning both directions stops a
// future clamp-everyone "fix" and a future param-wins regression alike.
func TestMCPLockedIdentityBeatsAgentParam(t *testing.T) {
	e := newMCPLockedEnv(t)

	// Mint worker's per-agent token (admin surface: shared token).
	status, raw := e.restAs(t, http.MethodPost, "/api/v1/agents/worker/token", mcpToken, "worker", "")
	if status != http.StatusCreated {
		t.Fatalf("mint worker token: status %d %s", status, raw)
	}
	var mint struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &mint); err != nil || mint.Token == "" {
		t.Fatalf("mint decode: %v\n%s", err, raw)
	}

	// The board itself (work route under strict mode: worker creates it).
	if status, body := e.restAs(t, http.MethodPost, "/api/v1/boards",
		mint.Token, "", `{"key":"lock"}`); status != http.StatusCreated {
		t.Fatalf("create board: status %d %s", status, body)
	}

	// Seed one task per direction (locked worker via REST; comments are
	// legal from backlog, no status dance needed).
	seed := func(title string) string {
		t.Helper()
		status, body := e.restAs(t, http.MethodPost, "/api/v1/boards/lock/tasks",
			mint.Token, "", `{"title":"`+title+`","description":"LIA-160 fixture"}`)
		if status != http.StatusCreated {
			t.Fatalf("create %q: status %d %s", title, status, body)
		}
		var task struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(body, &task); err != nil || task.Key == "" {
			t.Fatalf("create decode: %v %s", err, body)
		}
		return task.Key
	}

	// Direction 1 (strict env): locked worker + agent="victim" -> worker.
	k := seed("locked-beats-param")
	cm := e.callTask(t, mint.Token, "worker", "task_comment",
		map[string]any{"board": "lock", "key": k, "body": "hi", "agent": "victim"})
	if cm["author"] != "worker" {
		t.Fatalf("locked caller: comment author = %v, want worker (the LIA-160 hole — the param won)", cm["author"])
	}

	// Direction 2 (non-strict env — the only place an unlocked caller can
	// work with the shared token anyway): agent="outsider" still wins.
	e2 := newMCPEnv(t)
	if status, body := e2.restAs(t, http.MethodPost, "/api/v1/boards",
		mcpToken, "seed", `{"key":"open"}`); status != http.StatusCreated {
		t.Fatalf("create board (open): status %d %s", status, body)
	}
	status, body := e2.restAs(t, http.MethodPost, "/api/v1/boards/open/tasks",
		mcpToken, "seed", `{"title":"shared-keeps-param","description":"LIA-160 fixture"}`)
	if status != http.StatusCreated {
		t.Fatalf("create task (open): status %d %s", status, body)
	}
	var openTask struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(body, &openTask); err != nil || openTask.Key == "" {
		t.Fatalf("create decode (open): %v %s", err, body)
	}
	cm = e2.callTask(t, mcpToken, "", "task_comment",
		map[string]any{"board": "open", "key": openTask.Key, "body": "hi", "agent": "outsider"})
	if cm["author"] != "outsider" {
		t.Fatalf("unlocked caller: comment author = %v, want outsider (param authority regressed)", cm["author"])
	}
}
