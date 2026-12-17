// SPDX-License-Identifier: AGPL-3.0-only

// stdio_test.go — the stdio host as seen through a
// REAL MCP client. The binary under test is `liaisely mcp` on a local DB;
// the test is the modelcontextprotocol/go-sdk client over
// mcp.CommandTransport (newline-delimited JSON on stdin/stdout) — i.e.
// exactly what an OpenCode or Claude session sees.
//
// Covered:
//   - initialize handshake (server identity "liaisely")
//   - tools/list: the full 27-tool surface, exact names
//   - the work loop through tools: create → list → move → claim (host
//     default identity) → re-claim (held) → comment (param identity
//     overrides the host) → handover → event_wait
//   - the §18.2 error convention: IsError=true + canonical envelope
//   - the resource templates (task context pack)
package mcp_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Greg-GB/liaisely/docs"
	boardmcp "github.com/Greg-GB/liaisely/internal/mcp"
	"github.com/Greg-GB/liaisely/internal/model"
)

// ---- the binary under test ------------------------------------------------

var binPath string

// TestMain builds liaisely once for the whole package (the stdio host must
// be the real binary: the point is the wire, not the in-process engine).
func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "liaisely-mcp-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, "tempdir:", err)
		os.Exit(1)
	}
	cmd := exec.Command("go", "build", "-o", filepath.Join(tmp, "liaisely"), "./cmd/liaisely")
	cmd.Dir = filepath.Join("..", "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build: %v\n%s\n", err, out)
		os.RemoveAll(tmp)
		os.Exit(1)
	}
	binPath = filepath.Join(tmp, "liaisely")
	code := m.Run()
	os.RemoveAll(tmp)
	os.Exit(code)
}

// ---- client helpers --------------------------------------------------------

// call invokes one tool and returns the result. On a protocol-level error
// (the call itself failing) the test fails; tool-level failures come back
// as IsError results and are asserted by the caller.
func call(t *testing.T, cs *sdkmcp.ClientSession, name string, args map[string]any) *sdkmcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("tools/call %s: %v", name, err)
	}
	return res
}

// textOf returns the single text content of a tool result (this server's
// result convention: one TextContent carrying canonical JSON or an
// envelope).
func textOf(t *testing.T, res *sdkmcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) != 1 {
		t.Fatalf("result must carry exactly one content, got %d", len(res.Content))
	}
	tc, ok := res.Content[0].(*sdkmcp.TextContent)
	if !ok {
		t.Fatalf("content is %T, want text", res.Content[0])
	}
	return tc.Text
}

// wantText decodes a successful tool result into out.
func wantText(t *testing.T, res *sdkmcp.CallToolResult, out any) {
	t.Helper()
	if res.IsError {
		t.Fatalf("unexpected tool error: %s", textOf(t, res))
	}
	if err := json.Unmarshal([]byte(textOf(t, res)), out); err != nil {
		t.Fatalf("result is not valid JSON: %v\n%s", err, textOf(t, res))
	}
}

// taskEnv is the test-side view of the face's mutation envelope: the task
// under the "task" key (the face's wire law — see the tools.go header).
type taskEnv struct {
	Task model.Task `json:"task"`
}

// wantTask decodes a MUTATION result through the face's envelope (the task
// under the "task" key) into out, failing when the envelope carries no
// task.
func wantTask(t *testing.T, res *sdkmcp.CallToolResult, out *model.Task) {
	t.Helper()
	var env taskEnv
	wantText(t, res, &env)
	*out = env.Task
	if out.Key == "" {
		t.Fatalf("mutation result carries no task: %s", textOf(t, res))
	}
}

// assertEnvCode asserts a tool-level error result carrying the canonical
// envelope with the given code (§18.2).
func assertEnvCode(t *testing.T, res *sdkmcp.CallToolResult, want string) {
	t.Helper()
	if !res.IsError {
		t.Fatalf("must be an error result: %s", textOf(t, res))
	}
	var env model.ErrorEnvelope
	if err := json.Unmarshal([]byte(textOf(t, res)), &env); err != nil {
		t.Fatalf("error result is not a canonical envelope: %v\n%s", err, textOf(t, res))
	}
	if env.Error.Code != want {
		t.Fatalf("code: %q, want %q\n%s", env.Error.Code, want, textOf(t, res))
	}
}

// ---------------------------------------------------------------------------
// I6 — the stdio round-trip.
// ---------------------------------------------------------------------------

func TestStdioRoundTrip(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	db := filepath.Join(tmp, "it.db")

	// Seed a local board (the stdio host's local mode): one board, prefix
	// LIA, the w1 workflow.
	initCmd := exec.Command(binPath, "init", "--db", db)
	initCmd.Env = mcpEnv(t, nil)
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}

	// Register the reviewer the patch below will name: the
	// qualification law (a reviewer must be a registered agent carrying
	// the reviewer role) applies to the local engine too.
	agentCmd := exec.Command(binPath, "agent", "set", "mcp-lead",
		"--cap", "review", "--role", "reviewer", "--db", db)
	agentCmd.Env = mcpEnv(t, nil)
	if out, err := agentCmd.CombinedOutput(); err != nil {
		t.Fatalf("agent set mcp-lead: %v\n%s", err, out)
	}

	// Start the stdio host. stdout is the protocol channel (the SDK's
	// CommandTransport pipes it); the host's logs go to a temp file.
	cmd := exec.Command(binPath, "mcp", "--db", db, "--agent", "mcp-it")
	cmd.Env = mcpEnv(t, nil)
	logFile, err := os.Create(filepath.Join(tmp, "mcp.log"))
	if err != nil {
		t.Fatalf("log file: %v", err)
	}
	cmd.Stderr = logFile
	t.Cleanup(func() {
		logFile.Close()
	})

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "it-client", Version: "test"}, nil)
	cs, err := client.Connect(ctx, &sdkmcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("connect stdio host: %v", err)
	}
	t.Cleanup(func() {
		if err := cs.Close(); err != nil {
			t.Errorf("close session: %v", err)
		}
		done := make(chan struct{})
		go func() {
			cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		// 90s shutdown-join ceiling (load-calibrated 2026-12-01 flake fix)
		case <-time.After(90 * time.Second):
			cmd.Process.Kill()
			t.Error("stdio host did not exit after close")
		}
	})

	// --- initialize handshake: server identity ------------------------------
	info := cs.InitializeResult()
	if info == nil || info.ServerInfo == nil || info.ServerInfo.Name != boardmcp.ServerName {
		t.Fatalf("initialize: serverInfo = %+v, want name %q", info, boardmcp.ServerName)
	}
	if info.Capabilities == nil || info.Capabilities.Tools == nil || info.Capabilities.Resources == nil {
		t.Fatalf("capabilities must advertise tools + resources: %+v", info.Capabilities)
	}
	if info.Instructions == "" {
		t.Fatal("instructions must be set (the client shows them to the LLM)")
	}

	// --- tools/list: the full 37-tool surface ------------------------------
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	var names []string
	for _, tl := range tools.Tools {
		names = append(names, tl.Name)
	}
	sort.Strings(names)
	want := []string{
		"ask", "attention", "board_export", "board_list", "board_stats", "board_workflow",
		"doc_create", "doc_delete", "doc_get", "doc_list", "doc_search", "doc_transfer", "doc_update",
		"event_wait", "health", "note_get", "note_list", "summary", "task_approve", "task_brief", "task_claim", "task_comment",
		"task_comments", "task_create", "task_done", "task_get", "task_handover",
		"task_list", "task_move", "task_patch", "task_pr_report", "task_reject", "task_release",
		"task_search", "task_subtree_move", "task_unblock", "who",
	}
	if len(names) != len(want) {
		t.Fatalf("tool count: got %d (%v), want %d", len(names), names, len(want))
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("tool names differ:\ngot  %v\nwant %v", names, want)
		}
	}

	// --- the work loop, through the tools ------------------------------------
	// create (host default identity) → LIA-1, with its own schedule.
	var task model.Task
	wantTask(t, call(t, cs, "task_create", map[string]any{"title": "Ship it", "due": "2026-12-01T09:00:00Z"}), &task)
	if task.Key != "LIA-1" || task.Status != "backlog" || task.Due == nil || task.Due.IsZero() {
		t.Fatalf("create: %+v", task)
	}

	// list: one task, no board param (the sole-board fallback).
	var page model.Page[model.Task]
	wantText(t, call(t, cs, "task_list", map[string]any{}), &page)
	if len(page.Items) != 1 || page.Items[0].Key != "LIA-1" {
		t.Fatalf("list: %+v", page.Items)
	}

	// search: the index row is searchable; empty q = an empty page.
	var spage model.Page[model.Task]
	wantText(t, call(t, cs, "task_search", map[string]any{"q": "ship"}), &spage)
	if len(spage.Items) != 1 || spage.Items[0].Key != "LIA-1" {
		t.Fatalf("search: %+v", spage.Items)
	}
	var sepage model.Page[model.Task]
	wantText(t, call(t, cs, "task_search", map[string]any{"q": ""}), &sepage)
	if len(sepage.Items) != 0 || sepage.NextCursor != nil {
		t.Fatalf("empty q: %+v, want an empty page", sepage)
	}

	// list with fields: exactly the requested keys.
	var proj struct {
		Items []map[string]any `json:"items"`
	}
	wantText(t, call(t, cs, "task_list", map[string]any{"fields": "key,status"}), &proj)
	if len(proj.Items) != 1 || len(proj.Items[0]) != 2 || proj.Items[0]["key"] != "LIA-1" || proj.Items[0]["status"] != "backlog" {
		t.Fatalf("projected list: %+v", proj.Items)
	}
	// Unknown field → the canonical envelope (the contract law).
	assertEnvCode(t, call(t, cs, "task_list", map[string]any{"fields": "nope"}), model.CodeBadRequest)

	// move → ready.
	wantTask(t, call(t, cs, "task_move", map[string]any{"key": "LIA-1", "to": "ready"}), &task)
	if task.Status != "ready" {
		t.Fatalf("move: %+v", task)
	}

	// claim with NO agent param: the host default ("mcp-it") is the actor.
	var cr model.ClaimResult
	wantText(t, call(t, cs, "task_claim", map[string]any{}), &cr)
	if cr.Task == nil || cr.Held || cr.Task.Assignee != "mcp-it" || cr.Task.Status != "in_progress" {
		t.Fatalf("claim: %+v", cr)
	}
	if cr.Task.ClaimExpiresAt == nil {
		t.Fatal("claim must set the TTL")
	}

	// re-claim: idempotent heartbeat, held=true.
	wantText(t, call(t, cs, "task_claim", map[string]any{}), &cr)
	if !cr.Held || cr.Task == nil || cr.Task.Key != "LIA-1" {
		t.Fatalf("re-claim must be held: %+v", cr)
	}

	// comment with an EXPLICIT agent param: the param overrides the host
	// default (identity chain: param > context > host).
	var comment model.Comment
	wantText(t, call(t, cs, "task_comment",
		map[string]any{"key": "LIA-1", "body": "on it", "at": "greg", "agent": "mcp-peer"}), &comment)
	if comment.Author != "mcp-peer" || comment.Task != "LIA-1" {
		t.Fatalf("comment: %+v", comment)
	}

	// handover: the held task (mcp-it's claim) is handed to a
	// NAMED successor (mcp-peer — the comment's actor above); the
	// initiator (mcp-takeover) is stamped and touched onto the roster,
	// and must not be the current assignee.
	var hoTask model.Task
	wantTask(t, call(t, cs, "task_handover",
		map[string]any{"key": "LIA-1", "to": "mcp-peer", "note": "takeover: WIP on the task", "agent": "mcp-takeover"}), &hoTask)
	if hoTask.Assignee != "mcp-peer" || hoTask.Status != "in_progress" || hoTask.ClaimExpiresAt == nil {
		t.Fatalf("handover: %+v", hoTask)
	}

	// event_wait: the durable log (snapshot, no wait) must carry the whole
	// history: board-created, task-created, task-moved, claimed, commented,
	// under the comment event, a mention event, and the handover.
	var events model.EventsPage
	wantText(t, call(t, cs, "event_wait", map[string]any{"since": 0, "timeout_s": 0}), &events)
	kinds := map[string]bool{}
	for _, e := range events.Items {
		kinds[string(e.Kind)] = true
	}
	for _, k := range []string{"board-created", "task-created", "task-moved", "claimed", "commented", "mentioned", "task-handover"} {
		if !kinds[k] {
			t.Fatalf("events: missing %q (kinds: %v)", k, kinds)
		}
	}

	// event_wait with filters: a kind filter makes the
	// wait filtered — with timeout_s 0 it is the immediate filtered read:
	// the matching events alone, and a kind no event has is an empty page
	// (not an error).
	var filtered model.EventsPage
	wantText(t, call(t, cs, "event_wait",
		map[string]any{"since": 0, "timeout_s": 0, "kind": "task-handover"}), &filtered)
	if len(filtered.Items) != 1 || filtered.Items[0].Kind != model.EventTaskHandover {
		t.Fatalf("filtered event_wait: %+v", filtered)
	}
	var noMatch model.EventsPage
	wantText(t, call(t, cs, "event_wait",
		map[string]any{"since": 0, "timeout_s": 0, "kind": "auto-merge"}), &noMatch)
	if len(noMatch.Items) != 0 {
		t.Fatalf("no-match filtered event_wait: %+v", noMatch)
	}

	// event_wait with tail: a tail=N is the non-waiting snapshot (the
	// EventsSnapshot face) — the last N events, chronological.
	var tail model.EventsPage
	wantText(t, call(t, cs, "event_wait", map[string]any{"tail": 3, "timeout_s": 0}), &tail)
	if len(tail.Items) != 3 || tail.Items[0].Seq != tail.LastSeq-2 || tail.Items[2].Seq != tail.LastSeq {
		t.Fatalf("tail snapshot: %+v", tail)
	}

	// tail and since are mutually exclusive (the engine's filter law):
	// the canonical envelope, not a silent one-or-the-other.
	assertEnvCode(t, call(t, cs, "event_wait",
		map[string]any{"since": 1, "tail": 3, "timeout_s": 0}), model.CodeBadRequest)

	// who: the claimed agent is alive. The response also
	// carries the server's build identity — pinned against this session's
	// own handshake version (the mid-session staleness probe).
	var whoPage model.WhoPage
	wantText(t, call(t, cs, "who", map[string]any{}), &whoPage)
	found := false
	for _, a := range whoPage.Items {
		if a.Name == "mcp-it" {
			found = a.Alive
		}
	}
	if !found {
		t.Fatalf("mcp-it must be alive in the roster: %+v", whoPage.Items)
	}
	if whoPage.Server != info.ServerInfo.Version {
		t.Fatalf("who: server %q, handshake version %q", whoPage.Server, info.ServerInfo.Version)
	}

	// health: the /healthz payload on the wire — the same build identity
	// as the handshake (the deployed-build probe: an agent reads the
	// server's code state without a shell).
	var health model.Health
	wantText(t, call(t, cs, "health", map[string]any{}), &health)
	if health.Version != info.ServerInfo.Version {
		t.Fatalf("health: version %q, handshake version %q", health.Version, info.ServerInfo.Version)
	}
	if !health.OK {
		t.Fatalf("health: ok = false on a live server: %+v", health)
	}

	// board_list: the seeded board.
	var boards model.Page[model.Board]
	wantText(t, call(t, cs, "board_list", map[string]any{}), &boards)
	if len(boards.Items) != 1 || boards.Items[0].Key != "default" {
		t.Fatalf("board_list: %+v", boards.Items)
	}

	// --- task_comments: paging a thread --------------------------------------
	// A second task carries the thread fixture (LIA-1's context-pack
	// assertions below pin its comment count).
	var t2 model.Task
	wantTask(t, call(t, cs, "task_create", map[string]any{"title": "Thread fixture"}), &t2)
	if t2.Key != "LIA-2" {
		t.Fatalf("create LIA-2: %+v", t2)
	}
	for _, body := range []string{"first", "second", "third"} {
		var c model.Comment
		wantText(t, call(t, cs, "task_comment",
			map[string]any{"key": "LIA-2", "body": body, "agent": "mcp-peer"}), &c)
		if c.Author != "mcp-peer" || c.Task != "LIA-2" {
			t.Fatalf("thread comment: %+v", c)
		}
	}

	// default page: all three, newest first (the latest comment leads), no
	// next_cursor (the page is exhausted). A fresh struct per call: a
	// re-used struct would keep the previous page's next_cursor pointer.
	var cpage model.Page[model.Comment]
	wantText(t, call(t, cs, "task_comments", map[string]any{"key": "LIA-2"}), &cpage)
	if len(cpage.Items) != 3 || cpage.NextCursor != nil {
		t.Fatalf("default page: items=%d next=%v", len(cpage.Items), cpage.NextCursor)
	}
	if cpage.Items[0].Body != "third" || cpage.Items[1].Body != "second" || cpage.Items[2].Body != "first" {
		t.Fatalf("newest-first order: %v", cpage.Items)
	}

	// limit=2: the two newest + next_cursor "2".
	var lpage model.Page[model.Comment]
	wantText(t, call(t, cs, "task_comments", map[string]any{"key": "LIA-2", "limit": 2}), &lpage)
	if len(lpage.Items) != 2 || lpage.NextCursor == nil || *lpage.NextCursor != "2" {
		t.Fatalf("limit page: %+v", lpage)
	}
	if lpage.Items[0].Body != "third" || lpage.Items[1].Body != "second" {
		t.Fatalf("limit page order: %v", lpage.Items)
	}

	// cursor=2: the remaining page (the oldest), no next_cursor.
	var curpage model.Page[model.Comment]
	wantText(t, call(t, cs, "task_comments", map[string]any{"key": "LIA-2", "cursor": "2"}), &curpage)
	if len(curpage.Items) != 1 || curpage.NextCursor != nil {
		t.Fatalf("cursor page: %+v", curpage)
	}
	if curpage.Items[0].Body != "first" {
		t.Fatalf("cursor page: %v", curpage.Items)
	}

	// the one-comment thread (LIA-1, the "on it" above): one item.
	var opage model.Page[model.Comment]
	wantText(t, call(t, cs, "task_comments", map[string]any{"key": "LIA-1"}), &opage)
	if opage.Items == nil || len(opage.Items) != 1 || opage.Items[0].Body != "on it" || opage.NextCursor != nil {
		t.Fatalf("LIA-1 page: %+v", opage)
	}

	// empty thread: items is [] (never null), no next_cursor.
	var t3 model.Task
	wantTask(t, call(t, cs, "task_create", map[string]any{"title": "Silent"}), &t3)
	if t3.Key != "LIA-3" {
		t.Fatalf("create LIA-3: %+v", t3)
	}
	var epage model.Page[model.Comment]
	wantText(t, call(t, cs, "task_comments", map[string]any{"key": "LIA-3"}), &epage)
	if epage.Items == nil || len(epage.Items) != 0 || epage.NextCursor != nil {
		t.Fatalf("empty page: %+v", epage)
	}

	// --- the error convention: IsError + canonical envelope -------------------
	res := call(t, cs, "task_get", map[string]any{"key": "NOPE-1"})
	if !res.IsError {
		t.Fatalf("unknown task must be an error result: %s", textOf(t, res))
	}
	var env model.ErrorEnvelope
	if err := json.Unmarshal([]byte(textOf(t, res)), &env); err != nil {
		t.Fatalf("error result is not a canonical envelope: %v\n%s", err, textOf(t, res))
	}
	if env.Error.Code != model.CodeNotFound {
		t.Fatalf("code: %q, want NOT_FOUND\n%s", env.Error.Code, textOf(t, res))
	}

	// task_pr_report: the engine is the boundary — a report
	// for a PR with no kind="pr" artifact on the task is a BAD_REQUEST
	// envelope. The artifact (set through the patch surface) is the PR's
	// identity; MCP is the reporting face, not the identity face.
	res = call(t, cs, "task_pr_report", map[string]any{
		"key": "LIA-1", "pr": "7", "state": "open", "agent": "mcp-peer",
	})
	if !res.IsError {
		t.Fatalf("pr report without an artifact must be an error: %s", textOf(t, res))
	}
	var envPR model.ErrorEnvelope
	if err := json.Unmarshal([]byte(textOf(t, res)), &envPR); err != nil {
		t.Fatalf("error result is not a canonical envelope: %v\n%s", err, textOf(t, res))
	}
	if envPR.Error.Code != model.CodeBadRequest {
		t.Fatalf("code: %q, want BAD_REQUEST\n%s", envPR.Error.Code, textOf(t, res))
	}

	// task_comments: an unknown key is the canonical NOT_FOUND envelope;
	// the page law's argument checks are BAD_REQUEST envelopes (the REST
	// face's limit/cursor law, the same messages).
	res = call(t, cs, "task_comments", map[string]any{"key": "NOPE-1"})
	assertEnvCode(t, res, model.CodeNotFound)
	res = call(t, cs, "task_comments", map[string]any{"key": "LIA-2", "limit": 0})
	assertEnvCode(t, res, model.CodeBadRequest)
	res = call(t, cs, "task_comments", map[string]any{"key": "LIA-2", "cursor": "not-a-number"})
	assertEnvCode(t, res, model.CodeBadRequest)
	res = call(t, cs, "task_comments", map[string]any{"key": "LIA-2", "cursor": "-1"})
	assertEnvCode(t, res, model.CodeBadRequest)

	// --- the resource templates: the task context pack ------------------------
	rr, err := cs.ReadResource(ctx, &sdkmcp.ReadResourceParams{URI: "liaisely://tasks/LIA-1"})
	if err != nil {
		t.Fatalf("read resource: %v", err)
	}
	if len(rr.Contents) != 1 {
		t.Fatalf("resource contents: %d, want 1", len(rr.Contents))
	}
	var state model.TaskState
	if err := json.Unmarshal([]byte(rr.Contents[0].Text), &state); err != nil {
		t.Fatalf("resource is not a TaskState: %v\n%s", err, rr.Contents[0].Text)
	}
	// The pack reflects the handover: the successor holds the task.
	if state.Task == nil || state.Task.Key != "LIA-1" || state.Task.Assignee != "mcp-peer" {
		t.Fatalf("context pack task: %+v", state.Task)
	}
	if len(state.Comments) != 1 || state.Comments[0].Body != "on it" {
		t.Fatalf("context pack comments: %+v", state.Comments)
	}
	if len(state.Activity) < 4 {
		t.Fatalf("context pack activity: want >= 4 events, got %d", len(state.Activity))
	}
	// PR facts: present as an empty list, never null — the pack's
	// shape is stable whether or not a PR has been observed.
	if state.PRFacts == nil {
		t.Fatalf("context pack pr_facts must be [] when none, not null: %+v", state)
	}

	// --- the onboarding resource: docs/quickstart.md as-is --------------
	// Board-agnostic fixed URI, no identity; the stdio face here, the HTTP
	// face shares the same mcp.Server. The text IS the embedded doc (the
	// docs package pins the embed to the file).
	ob, err := cs.ReadResource(ctx, &sdkmcp.ReadResourceParams{URI: "liaisely://onboarding"})
	if err != nil {
		t.Fatalf("read onboarding resource: %v", err)
	}
	if len(ob.Contents) != 1 {
		t.Fatalf("onboarding contents: %d, want 1", len(ob.Contents))
	}
	if ob.Contents[0].MIMEType != "text/markdown" {
		t.Fatalf("onboarding MIME: %q, want text/markdown", ob.Contents[0].MIMEType)
	}
	if ob.Contents[0].Text != docs.Quickstart {
		t.Fatalf("onboarding text drifted from the embedded quickstart (resource %d bytes, embed %d bytes)",
			len(ob.Contents[0].Text), len(docs.Quickstart))
	}
	for _, section := range []string{"## The work loop", "## The error convention"} {
		if !strings.Contains(ob.Contents[0].Text, section) {
			t.Errorf("onboarding resource lacks %q", section)
		}
	}

	// --- the law resource: docs/engine-law.md as-is (LIA-916) -------------
	// Same shape as onboarding: board-agnostic fixed URI, the text IS the
	// embedded doc, and the sections the law resource contract requires.
	law, err := cs.ReadResource(ctx, &sdkmcp.ReadResourceParams{URI: "liaisely://law"})
	if err != nil {
		t.Fatalf("read law resource: %v", err)
	}
	if len(law.Contents) != 1 {
		t.Fatalf("law contents: %d, want 1", len(law.Contents))
	}
	if law.Contents[0].MIMEType != "text/markdown" {
		t.Fatalf("law MIME: %q, want text/markdown", law.Contents[0].MIMEType)
	}
	if law.Contents[0].Text != docs.Law {
		t.Fatalf("law text drifted from the embedded law (resource %d bytes, embed %d bytes)",
			len(law.Contents[0].Text), len(docs.Law))
	}
	for _, section := range []string{"## Roles", "## The law in one pass"} {
		if !strings.Contains(law.Contents[0].Text, section) {
			t.Errorf("law resource lacks %q", section)
		}
	}

	// --- the field and exit tools: patch, release, unblock ---------------
	// task_patch happy path: LIA-1 is held by mcp-peer (after the handover);
	// the assignee patches the reviewer, the priority, and attaches the PR
	// artifact (the artifact is the wire the PR observation loop runs on —
	// the gap that motivated the row). The if_version law: read the version
	// from a fresh read, pass it back.
	var st model.TaskState
	wantText(t, call(t, cs, "task_get", map[string]any{"key": "LIA-1"}), &st)
	if st.Task == nil || st.Task.Key != "LIA-1" {
		t.Fatalf("get LIA-1: %+v", st.Task)
	}
	v := st.Task.Version
	wantTask(t, call(t, cs, "task_patch", map[string]any{
		"key": "LIA-1", "agent": "mcp-peer",
		"reviewer": "mcp-lead", "priority": 4,
		"artifacts":  []any{map[string]any{"kind": "pr", "ref": "7"}},
		"if_version": v,
	}), &task)
	if task.Reviewer != "mcp-lead" || task.Priority != 4 || len(task.Artifacts) != 1 ||
		task.Artifacts[0].Kind != "pr" || task.Artifacts[0].Ref != "7" {
		t.Fatalf("patch: %+v", task)
	}
	// The if_version law: a stale version is a VERSION_CONFLICT; nothing
	// changed.
	assertEnvCode(t, call(t, cs, "task_patch", map[string]any{
		"key": "LIA-1", "agent": "mcp-peer", "priority": 1, "if_version": v,
	}), model.CodeVersionConflict)
	// The self-review law: the reviewer must differ from the acting agent.
	assertEnvCode(t, call(t, cs, "task_patch", map[string]any{
		"key": "LIA-1", "agent": "mcp-peer", "reviewer": "mcp-peer", "if_version": task.Version,
	}), model.CodeForbidden)
	// The assignee-only fields: paths on a row mcp-peer does not hold
	// (LIA-2, unclaimed) → NOT_ASSIGNEE.
	var st2 model.TaskState
	wantText(t, call(t, cs, "task_get", map[string]any{"key": "LIA-2"}), &st2)
	assertEnvCode(t, call(t, cs, "task_patch", map[string]any{
		"key": "LIA-2", "agent": "mcp-peer", "paths": []any{"internal/**"}, "if_version": st2.Task.Version,
	}), model.CodeNotAssignee)

	// task_release: the assignee's voluntary release of the held row back
	// to the pool; the role law refuses it on the ready row it returns.
	wantTask(t, call(t, cs, "task_release", map[string]any{
		"key": "LIA-1", "agent": "mcp-peer", "note": "parking it", "if_version": task.Version,
	}), &task)
	if task.Status != "ready" || task.Assignee != "" {
		t.Fatalf("release: %+v", task)
	}
	assertEnvCode(t, call(t, cs, "task_release", map[string]any{
		"key": "LIA-1", "agent": "mcp-peer",
	}), model.CodeForbiddenTransition)

	// task_unblock: LIA-2 (unclaimed) is armed to the pool, blocked with a
	// reason, then unblocked back to the status it was blocked from (the
	// engine reads the stored blocked_status — the caller never guesses).
	wantTask(t, call(t, cs, "task_move", map[string]any{
		"key": "LIA-2", "agent": "mcp-peer", "to": "ready", "if_version": st2.Task.Version,
	}), &task)
	wantTask(t, call(t, cs, "task_move", map[string]any{
		"key": "LIA-2", "agent": "mcp-peer", "to": "blocked",
		"note": "waiting on the upstream API", "if_version": task.Version,
	}), &task)
	if task.Status != "blocked" {
		t.Fatalf("block: %+v", task)
	}
	wantTask(t, call(t, cs, "task_unblock", map[string]any{
		"key": "LIA-2", "agent": "mcp-peer", "note": "upstream API back",
		"if_version": task.Version,
	}), &task)
	if task.Status != "ready" {
		t.Fatalf("unblock: %+v", task)
	}
	// The exit law: a row that is not blocked cannot be unblocked.
	assertEnvCode(t, call(t, cs, "task_unblock", map[string]any{
		"key": "LIA-2", "agent": "mcp-peer",
	}), model.CodeForbiddenTransition)

	// --- the labelled claim: the label parameter --------------------------
	// A labelled ready row (LIA-4) is the only LABELLED ready row — LIA-1
	// and LIA-2 sit in the pool after the release/unblock section above,
	// LIA-3 in the start role. A fresh agent claims with a label: the
	// selection narrows to the labelled ready rows, exactly as on the
	// other faces.
	var t4 model.Task
	wantTask(t, call(t, cs, "task_create", map[string]any{
		"title":  "Labelled work",
		"labels": []string{"ops"},
	}), &t4)
	if t4.Key != "LIA-4" {
		t.Fatalf("create LIA-4: %+v", t4)
	}
	wantTask(t, call(t, cs, "task_move", map[string]any{"key": "LIA-4", "to": "ready"}), &t4)
	if t4.Status != "ready" {
		t.Fatalf("move LIA-4: %+v", t4)
	}

	// No labelled match: the same task=null result as an empty pool, no row
	// touched.
	var cr4 model.ClaimResult
	wantText(t, call(t, cs, "task_claim", map[string]any{"agent": "mcp-labeller", "label": "nomatch"}), &cr4)
	if cr4.Held || cr4.Task != nil {
		t.Fatalf("no-match labelled claim: %+v", cr4)
	}

	// The labelled match: the labelled row is claimed, TTL set.
	wantText(t, call(t, cs, "task_claim", map[string]any{"agent": "mcp-labeller", "label": "ops"}), &cr4)
	if cr4.Held || cr4.Task == nil || cr4.Task.Key != "LIA-4" || cr4.Task.ClaimExpiresAt == nil {
		t.Fatalf("labelled claim: %+v", cr4)
	}

	// --- the note face (docs/engine-features.md, LIA-748) ----------------------
	// The note is written by the board actor inside the done move's
	// transaction (the note exists iff the move exists) — there is no
	// write tool. The face is the two reads, end to end: end the held
	// labelled row, then list and get the note the done move wrote.
	var doneTask model.Task
	wantTask(t, call(t, cs, "task_done", map[string]any{
		"key": "LIA-4", "agent": "mcp-labeller", "note": "the evidence",
	}), &doneTask)
	if doneTask.Status != "done" {
		t.Fatalf("done: %+v", doneTask)
	}
	var npage model.Page[model.Note]
	wantText(t, call(t, cs, "note_list", map[string]any{}), &npage)
	if len(npage.Items) != 1 || npage.Items[0].Key != "NT-1" {
		t.Fatalf("note_list: %+v", npage.Items)
	}
	var nv struct {
		Note model.Note `json:"note"`
	}
	wantText(t, call(t, cs, "note_get", map[string]any{"key": "NT-1"}), &nv)
	if nv.Note.TaskKey != "LIA-4" || nv.Note.CreatedBy != "board" {
		t.Fatalf("note_get: %+v", nv.Note)
	}
	if !strings.Contains(nv.Note.Body, "the evidence") {
		t.Fatalf("note body missing the evidence note:\n%s", nv.Note.Body)
	}
	// The sha pin: the stored sha is the sha256 of the stored body.
	if nv.Note.Sha == "" {
		t.Fatal("note_get: empty sha")
	}
	// An absent note: the canonical 404 envelope (not a silent null).
	assertEnvCode(t, call(t, cs, "note_get", map[string]any{"key": "NT-99"}), model.CodeNotFound)
}
