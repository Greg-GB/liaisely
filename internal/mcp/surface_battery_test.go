// SPDX-License-Identifier: AGPL-3.0-only

package mcp_test

// surface_battery_test.go — in-process handler coverage (M14, LIA-608).
// The stdio round-trip pins the wire through the real binary; this file
// pins the handlers: every tool on the surface, driven through
// HTTPHandler against a real engine on a temp DB. The stdio binary
// run is a separate process and adds no in-process coverage, so the
// handlers are exercised here, in package, where the bar can see them.
//
// Claim picks the best ready row, not a named one — the battery reads
// every created/claimed key back out of the tool result instead of
// assuming the counter, so it pins the handlers without racing the
// engine's selection law.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	boardmcp "github.com/Greg-GB/liaisely/internal/mcp"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/service"
	"github.com/Greg-GB/liaisely/internal/store"
)

var keyRe = regexp.MustCompile(`"key":"([A-Z0-9]+-\d+)"`)

var versionRe = regexp.MustCompile(`"version":(\d+)`)

// versionOf reads the task version out of a tool result text.
func versionOf(text string) int {
	m := versionRe.FindStringSubmatch(text)
	if len(m) != 2 {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// keyOf reads the first task key out of a tool result text.
func keyOf(text string) string {
	m := keyRe.FindStringSubmatch(text)
	if len(m) != 2 {
		return ""
	}
	return m[1]
}

type surface struct {
	t  *testing.T
	ts *httptest.Server
	id int
}

func newSurface(t *testing.T) *surface {
	t.Helper()
	db, err := store.Open(t.TempDir() + "/battery.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	svc := service.NewCore(logic.New(db))
	ctx := context.Background()
	ready := func(key string) {
		if _, err := svc.MoveTask(ctx, "w1", key, "ready", "queue", nil, "op"); err != nil {
			t.Fatalf("seed ready %s: %v", key, err)
		}
	}
	mk := func(title, actor string, spec func(*model.TaskSpec)) string {
		s := model.TaskSpec{Title: title}
		if spec != nil {
			spec(&s)
		}
		got, err := svc.CreateTask(ctx, "w1", s, actor)
		if err != nil {
			t.Fatalf("seed %s: %v", title, err)
		}
		return got.Key
	}
	if _, err := svc.CreateBoard(ctx, model.BoardSpec{Name: "W", Key: "w1", Prefix: "W1", Workflow: model.W2ReviewGated}, "op"); err != nil {
		t.Fatalf("seed board: %v", err)
	}
	t1 := mk("battery t1", "op", func(s *model.TaskSpec) {
		s.Artifacts = []model.Artifact{{Kind: "pr", Ref: "42"}}
	})
	t2 := mk("battery t2", "w2agent", func(s *model.TaskSpec) { s.Reviewer = "rev" })
	t3 := mk("battery t3", "op", nil)
	ready(t1)
	ready(t2)
	ready(t3)
	if _, err := svc.AddComment(ctx, "w1", t1, "a seed note", "", "op"); err != nil {
		t.Fatalf("seed comment: %v", err)
	}
	now := time.Now().UTC()
	if _, err := svc.ReportPRFact(ctx, "w1", t1, model.PRFactReport{PR: "42", State: "merged", MergedAt: &now, MergeCommit: "abc123"}, "op"); err != nil {
		t.Fatalf("seed pr fact: %v", err)
	}
	if _, err := svc.ClaimTask(ctx, "w1", t2, "w2agent"); err != nil {
		t.Fatalf("seed claim: %v", err)
	}
	h := boardmcp.New(svc, "bat", "w1", "battery", slog.New(slog.NewTextHandler(io.Discard, nil)))
	ts := httptest.NewServer(h.HTTPHandler())
	t.Cleanup(ts.Close)
	return &surface{t: t, ts: ts}
}

// rpc posts one JSON-RPC frame and returns the result object (no
// protocol error; tool-level errors ride back as IsError results).
func (s *surface) rpc(method string, params map[string]any) map[string]any {
	s.t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": s.id, "method": method, "params": params})
	s.id++
	req, _ := http.NewRequest("POST", s.ts.URL, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res2, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("post %s: %v", method, err)
	}
	raw, _ := io.ReadAll(res2.Body)
	res2.Body.Close()
	if res2.StatusCode != http.StatusOK {
		s.t.Fatalf("%s: status %d: %s", method, res2.StatusCode, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		s.t.Fatalf("%s: bad reply: %v\n%s", method, err, raw)
	}
	if out["error"] != nil {
		s.t.Fatalf("%s: JSON-RPC error: %v", method, out["error"])
	}
	r, _ := out["result"].(map[string]any)
	return r
}

// call runs one tool and returns the result object.
func (s *surface) call(name string, args map[string]any) map[string]any {
	s.t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	return s.rpc("tools/call", map[string]any{"name": name, "arguments": args})
}

// okText runs a tool and asserts a non-error result, returning its text.
func (s *surface) okText(name string, args map[string]any) string {
	s.t.Helper()
	r := s.call(name, args)
	if isError(r) {
		s.t.Fatalf("%s: unexpected IsError result: %v", name, r)
	}
	content, _ := r["content"].([]any)
	if len(content) == 0 {
		s.t.Fatalf("%s: no content: %v", name, r)
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	return text
}

// fails runs a tool and asserts an IsError result (the §18.2 error
// convention: a tool-level refusal is a result, not a protocol error).
func (s *surface) fails(name string, args map[string]any) {
	s.t.Helper()
	if !isError(s.call(name, args)) {
		s.t.Fatalf("%s: expected an IsError result, got none", name)
	}
}

func isError(r map[string]any) bool {
	v, _ := r["isError"].(bool)
	return v
}

// TestSurfaceBattery — every tool on the surface, read and write,
// against a real engine. The data assertions are light on purpose:
// the engine's own tests pin the behavior; this file's job is that
// each handler runs and answers on the wire shape.
func TestSurfaceBattery(t *testing.T) {
	s := newSurface(t)

	// initialize + tools/list: the handshake and the surface listing.
	if r := s.rpc("initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"clientInfo":      map[string]any{"name": "battery", "version": "1"},
		"capabilities":    map[string]any{},
	}); r == nil {
		t.Fatal("initialize: no result")
	}
	if r := s.rpc("tools/list", map[string]any{}); r == nil {
		t.Fatal("tools/list: no result")
	}

	// ---- reads (the board defaults to the host's board)
	s.okText("board_list", nil)
	s.okText("board_workflow", nil)
	s.okText("board_stats", nil)
	s.okText("board_export", nil)
	s.okText("who", nil)
	s.okText("who", map[string]any{"board": "w1"})
	s.okText("health", nil)
	s.okText("attention", nil)
	s.okText("attention", map[string]any{"board": "w1", "actor": "rev", "limit": 10})
	s.okText("summary", nil)
	s.okText("summary", map[string]any{"board": "w1", "actor": "op"})
	s.okText("event_wait", map[string]any{"timeout_s": 0})
	s.okText("event_wait", map[string]any{"board": "w1", "since": 0, "timeout_s": 0, "kind": "task-created"})
	s.okText("event_wait", map[string]any{"tail": 3, "timeout_s": 0})
	s.fails("event_wait", map[string]any{"since": 1, "tail": 3, "timeout_s": 0})
	s.okText("task_list", nil)
	s.okText("task_list", map[string]any{"status": "ready", "limit": 5, "fields": "key,title,status"})
	s.okText("task_list", map[string]any{"assignee": "w2agent"})
	// The read error paths: unknown keys are named refusals, not panics.
	s.fails("board_stats", map[string]any{"board": "nope"})
	s.fails("task_get", map[string]any{"key": "nope"})
	s.fails("task_brief", map[string]any{"key": "nope"})

	// ---- the work loop through the tools
	got := s.okText("task_get", map[string]any{"key": "W1-1"})
	if got == "" {
		t.Fatal("task_get: empty text")
	}
	s.okText("task_brief", map[string]any{"key": "W1-1"})
	s.okText("task_comments", map[string]any{"key": "W1-1"})
	s.okText("task_search", map[string]any{"q": "battery"})
	s.okText("task_search", map[string]any{"q": "   "})

	// create + queue + comment + patch on the first new row.
	c1 := keyOf(s.okText("task_create", map[string]any{"title": "battery c1"}))
	if c1 == "" {
		t.Fatal("task_create: no key in result")
	}
	s.okText("task_move", map[string]any{"key": c1, "to": "ready", "note": "queue"})
	s.okText("task_comment", map[string]any{"key": c1, "body": "a comment", "at": "op"})
	s.okText("task_patch", map[string]any{"key": c1, "priority": 1, "if_version": versionOf(s.okText("task_get", map[string]any{"key": c1}))})

	// claim → release through the tools (the key comes back from the
	// claim result: selection is the engine's call).
	claim1 := keyOf(s.okText("task_claim", map[string]any{"agent": "bat"}))
	if claim1 == "" {
		t.Fatal("task_claim: no key in result")
	}
	s.okText("task_claim", map[string]any{"agent": "bat", "label": "nomatch"})
	s.okText("task_release", map[string]any{"key": claim1, "note": "pool"})

	// block + unblock through the tools.
	s.okText("task_move", map[string]any{"key": "W1-3", "to": "blocked", "note": "waiting"})
	s.okText("task_unblock", map[string]any{"key": "W1-3", "note": "cleared"})

	// handover: bat (not w2agent) moves the held row to bat; then the
	// self-handover refusal — bat now holds it, so bat may not initiate.
	s.okText("task_handover", map[string]any{
		"key": "W1-2", "to": "bat", "note": "taking over", "agent": "bat",
	})
	s.fails("task_handover", map[string]any{
		"key": "W1-2", "to": "op", "note": "nope", "agent": "bat",
	})

	// subtree move on a leaf, back to blocked from ready.
	s.okText("task_subtree_move", map[string]any{"key": c1, "to": "blocked", "note": "parked", "agent": "op"})

	// the review gate through the tools: claim the best ready row,
	// push it through review, reject, re-review, approve.
	claim2 := keyOf(s.okText("task_claim", map[string]any{"agent": "bat"}))
	if claim2 == "" {
		t.Fatal("review claim: no key in result")
	}
	s.okText("task_move", map[string]any{"key": claim2, "to": "review", "note": "ready for review", "agent": "bat"})
	s.okText("task_reject", map[string]any{"key": claim2, "note": "fix the flake", "agent": "rev"})
	s.okText("task_move", map[string]any{"key": claim2, "to": "review", "note": "fixed", "agent": "bat"})
	s.okText("task_approve", map[string]any{"key": claim2, "note": "ship it", "agent": "rev"})

	// done through the tool: create one more row, queue it, claim the
	// next row, finish it.
	c3 := keyOf(s.okText("task_create", map[string]any{"title": "battery c3"}))
	s.okText("task_move", map[string]any{"key": c3, "to": "ready", "note": "queue"})
	claim3 := keyOf(s.okText("task_claim", map[string]any{"agent": "bat"}))
	if claim3 == "" {
		t.Fatal("done claim: no key in result")
	}
	s.okText("task_done", map[string]any{"key": claim3, "note": "the work is done"})

	// the PR fact through the tool: the merged observation carries its
	// required pair, then the review verdict rides orthogonal to state.
	s.okText("task_pr_report", map[string]any{
		"key": "W1-1", "pr": "42", "state": "merged",
		"merged_at": "2026-11-27T00:00:00Z", "merge_commit": "abc123",
	})
	s.okText("task_pr_report", map[string]any{
		"key": "W1-1", "pr": "42", "review_verdict": "pass",
		"review_note": "the findings comment",
	})
	s.fails("task_pr_report", map[string]any{"key": "W1-1", "pr": "42", "state": "merged"})

	// ask: the LLM-gated query. With no LLM surface configured the
	// handler must refuse with a named error, never panic.
	s.call("ask", map[string]any{"question": "what is blocked"})

	// resources: all five templates read.
	for _, uri := range []string{
		"liaisely://boards/w1",
		"liaisely://tasks/W1-1",
		"liaisely://workflow/w1",
		"liaisely://onboarding",
		"liaisely://law",
	} {
		if r := s.rpc("resources/read", map[string]any{"uri": uri}); r == nil {
			t.Fatalf("resources/read %s: no result", uri)
		}
	}
	// an unknown template is a protocol-level refusal (a JSON-RPC error
	// is legitimate here: the URI matches no registered template).
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": s.id, "method": "resources/read",
		"params": map[string]any{"uri": "liaisely://nope/x"},
	})
	s.id++
	req, _ := http.NewRequest("POST", s.ts.URL, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, _ := http.DefaultClient.Do(req)
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode == http.StatusOK && bytes.Contains(raw, []byte(`"result"`)) {
		t.Fatalf("resources/read unknown template: want a refusal, got %s", raw)
	}
}

// TestBoardStatsBoardScoping pins the board_stats face fix end to end
// through the wire: the tool's input schema declares its board parameter, the parameter routes to the board-scoped read (every
// field scoped to the named board), an absent parameter stays the global
// view (the tool's historical shape), and an unknown board is an IsError
// refusal — never a silent global payload. The fixture's two boards
// carry different shapes, so a dropped parameter (the defect: the tool
// was registered with an empty input, the board silently ignored) fails
// every assertion.
func TestBoardStatsBoardScoping(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/statscope.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	svc := service.NewCore(logic.New(db))
	ctx := context.Background()
	if _, err := svc.CreateBoard(ctx, model.BoardSpec{
		Name: "One", Key: "w1", Prefix: "W1", Workflow: model.W1Default,
	}, "op"); err != nil {
		t.Fatalf("board w1: %v", err)
	}
	if _, err := svc.CreateBoard(ctx, model.BoardSpec{
		Name: "Two", Key: "w2", Prefix: "W2", Workflow: model.W1Default,
	}, "op"); err != nil {
		t.Fatalf("board w2: %v", err)
	}
	// Board w1: two ready rows. Board w2: one ready row and one blocked
	// row — the shapes differ, so a leak in either direction is visible.
	for i := range 2 {
		tau, err := svc.CreateTask(ctx, "w1", model.TaskSpec{Title: "w1 ready"}, "op")
		if err != nil {
			t.Fatalf("w1 task %d: %v", i, err)
		}
		if _, err := svc.MoveTask(ctx, "w1", tau.Key, "ready", "queue", nil, "op"); err != nil {
			t.Fatalf("w1 move %s: %v", tau.Key, err)
		}
	}
	w2Ready, err := svc.CreateTask(ctx, "w2", model.TaskSpec{Title: "w2 ready"}, "op")
	if err != nil {
		t.Fatalf("w2 ready: %v", err)
	}
	if _, err := svc.MoveTask(ctx, "w2", w2Ready.Key, "ready", "queue", nil, "op"); err != nil {
		t.Fatalf("w2 move ready: %v", err)
	}
	w2Blocked, err := svc.CreateTask(ctx, "w2", model.TaskSpec{Title: "w2 blocked"}, "op")
	if err != nil {
		t.Fatalf("w2 blocked: %v", err)
	}
	if _, err := svc.MoveTask(ctx, "w2", w2Blocked.Key, "ready", "queue", nil, "op"); err != nil {
		t.Fatalf("w2 move ready: %v", err)
	}
	if _, err := svc.MoveTask(ctx, "w2", w2Blocked.Key, "blocked", "waiting", nil, "op"); err != nil {
		t.Fatalf("w2 move blocked: %v", err)
	}

	h := boardmcp.New(svc, "sc", "w1", "scoping", slog.New(slog.NewTextHandler(io.Discard, nil)))
	ts := httptest.NewServer(h.HTTPHandler())
	t.Cleanup(ts.Close)
	s := &surface{t: t, ts: ts}

	// The input schema declares board: the contract fix. Before the
	// parameter was declared (empty input), a caller could not even send
	// it — the schema is the face of the parameter.
	list := s.rpc("tools/list", map[string]any{})
	tools, _ := list["tools"].([]any)
	var declared bool
	for _, tl := range tools {
		tool, _ := tl.(map[string]any)
		if tool["name"] != "board_stats" {
			continue
		}
		declared = true
		schema, _ := tool["inputSchema"].(map[string]any)
		props, _ := schema["properties"].(map[string]any)
		if _, ok := props["board"]; !ok {
			t.Fatalf("board_stats inputSchema lacks the board property: %v", schema)
		}
	}
	if !declared {
		t.Fatal("board_stats missing from tools/list")
	}

	statsOf := func(args map[string]any) model.Stats {
		var st model.Stats
		if err := json.Unmarshal([]byte(s.okText("board_stats", args)), &st); err != nil {
			t.Fatalf("board_stats %v: bad payload: %v", args, err)
		}
		return st
	}

	// Absent board: the global view across all boards (unchanged).
	if st := statsOf(nil); st.ByStatus["ready"] != 3 || st.ByStatus["blocked"] != 1 {
		t.Fatalf("global by_status: %+v, want ready=3 blocked=1", st.ByStatus)
	}
	// board w1: scoped to w1 — w2's rows must not appear.
	if st := statsOf(map[string]any{"board": "w1"}); st.ByStatus["ready"] != 2 || st.ByStatus["blocked"] != 0 {
		t.Fatalf("w1 by_status: %+v, want ready=2 blocked=0", st.ByStatus)
	}
	// board w2: scoped to w2 — w1's rows must not appear.
	if st := statsOf(map[string]any{"board": "w2"}); st.ByStatus["ready"] != 1 || st.ByStatus["blocked"] != 1 {
		t.Fatalf("w2 by_status: %+v, want ready=1 blocked=1", st.ByStatus)
	}
	if st := statsOf(map[string]any{"board": "w2"}); st.BlockedOldest == nil || st.BlockedOldest.Key != w2Blocked.Key {
		t.Fatalf("w2 blocked_oldest: %+v, want %s", st.BlockedOldest, w2Blocked.Key)
	}
	// Unknown board: an IsError refusal (NOT_FOUND), not a silent global
	// payload — the §18.2 convention.
	s.fails("board_stats", map[string]any{"board": "nope"})
}

// TestHealthToolPayload pins the health face end to end through the wire:
// the tool is registered with no input parameters, answers with the
// /healthz payload (ok, the engine's stamped version, the durable seq,
// uptime), and the version equals the who face's server field — the one
// build identity the /healthz and who faces report. The integrity reader
// overlays the server's signal when wired (the api server's sticky
// quick_check state); unwired (the local stdio host), the engine's own
// value stands — the tool never fabricates an integrity reading.
func TestHealthToolPayload(t *testing.T) {
	db, err := store.Open(t.TempDir() + "/health.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	core := logic.New(db)
	core.SetVersion("build-xyz") // the production wiring stamps both faces from one value
	svc := service.NewCore(core)
	ctx := context.Background()
	if _, err := svc.CreateBoard(ctx, model.BoardSpec{
		Name: "Health", Key: "w1", Prefix: "W1", Workflow: model.W1Default,
	}, "op"); err != nil {
		t.Fatalf("board: %v", err)
	}

	// The wired host: the fake reader stands in for the api server's
	// sticky quick_check state (server.go wires the real one).
	h := boardmcp.New(svc, "hp", "w1", "build-xyz", slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.WithIntegrity(func() string { return "degraded" })
	ts := httptest.NewServer(h.HTTPHandler())
	t.Cleanup(ts.Close)
	s := &surface{t: t, ts: ts}

	// The tool is registered on the surface.
	list := s.rpc("tools/list", map[string]any{})
	tools, _ := list["tools"].([]any)
	var declared bool
	for _, tl := range tools {
		tool, _ := tl.(map[string]any)
		if tool["name"] == "health" {
			declared = true
		}
	}
	if !declared {
		t.Fatal("health missing from tools/list")
	}

	var hp model.Health
	if err := json.Unmarshal([]byte(s.okText("health", nil)), &hp); err != nil {
		t.Fatalf("health: bad payload: %v", err)
	}
	if !hp.OK {
		t.Errorf("health: ok = false on a live engine")
	}
	if hp.Version != "build-xyz" {
		t.Errorf("health: version %q, want the stamped build identity", hp.Version)
	}
	if hp.Seq <= 0 {
		t.Errorf("health: seq = %d, want the durable position (> 0 after the board seed)", hp.Seq)
	}
	if hp.UptimeS < 0 {
		t.Errorf("health: uptime_s = %d, want non-negative", hp.UptimeS)
	}
	if hp.Integrity != "degraded" {
		t.Errorf("health: integrity %q, want the wired reader's value", hp.Integrity)
	}

	// The version equals the who face's server field: one build identity
	// across the faces (the deployed-build probe).
	var whoPage model.WhoPage
	if err := json.Unmarshal([]byte(s.okText("who", nil)), &whoPage); err != nil {
		t.Fatalf("who: bad payload: %v", err)
	}
	if whoPage.Server != hp.Version {
		t.Errorf("who server %q != health version %q", whoPage.Server, hp.Version)
	}

	// The unwired host (the local stdio shape): the engine's own value
	// stands — empty, never a fabricated reading.
	h2 := boardmcp.New(svc, "hp2", "w1", "build-xyz", slog.New(slog.NewTextHandler(io.Discard, nil)))
	ts2 := httptest.NewServer(h2.HTTPHandler())
	t.Cleanup(ts2.Close)
	s2 := &surface{t: t, ts: ts2}
	var hp2 model.Health
	if err := json.Unmarshal([]byte(s2.okText("health", nil)), &hp2); err != nil {
		t.Fatalf("health (unwired): bad payload: %v", err)
	}
	if hp2.Integrity != "" {
		t.Errorf("health (unwired): integrity %q, want the engine's empty value", hp2.Integrity)
	}
	if hp2.Version != "build-xyz" {
		t.Errorf("health (unwired): version %q, want the stamped build identity", hp2.Version)
	}
}
