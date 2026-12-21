// SPDX-License-Identifier: AGPL-3.0-only

// openapi_test.go — test I10 (plan §25.2): the OpenAPI contract check.
//
// openapi.json (repo root) is the machine-readable source of truth for
// clients (the future TS UI generates types from it). This test proves the
// live server implements it, in both directions:
//
//  1. the spec loads and validates (a broken spec is a CI red at the source,
//     not a warning at the edge),
//  2. EVERY operation in the spec is exercised against a real server over
//     real HTTP (httptest): the request conforms to the spec (method, path,
//     query params, body, auth) and the response conforms (status + schema),
//  3. spec operations that declare an error status are checked on the error
//     path too (the envelope conforms to the spec's declared error), while
//     unknown routes and method mismatches — which have no spec operation by
//     definition — are asserted on the canonical envelope (plan §18.2).
//
// Spec-vs-implementation drift turns CI red here, which is the point: the
// spec is a type source, so it must never silently lie.
package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/digest"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/report"
)

// specHost must match the spec's servers entry: the legacy router matches
// requests against the declared server URL, so the SYNTHETIC request used
// for spec routing carries this host, while the real HTTP goes to the
// httptest server (different host, identical shape).
const specHost = "http://localhost:8790"

const (
	testToken = "contract-token"
	testAgent = "contract-test"
)

// testEnv bundles the live server and the loaded spec for one I10 run.
type testEnv struct {
	ts     *httptest.Server
	router routers.Router
	opts   *openapi3filter.Options
	// coverage: every spec operation exercised so far, by operationId.
	coverage map[string]bool
}

// check performs ONE spec operation end-to-end:
//
//  1. send the real HTTP call to the live server (token + agent headers),
//  2. assert the expected status,
//  3. route a synthetic request (spec host) against openapi.json and assert
//     it lands on the named operation,
//  4. validate the request against the spec (params, body, auth shape),
//  5. validate the response against the spec (status + schema).
//
// out, when non-nil, receives the decoded body (flow bookkeeping: task keys
// and versions).
func (e *testEnv) check(t *testing.T, method, path, rawQuery string, headers map[string]string, body []byte, wantStatus int, opID string, out any) {
	t.Helper()
	ctx := t.Context()

	// --- 1. real call -------------------------------------------------------
	// The real call carries the same query as the spec-routed one, so the
	// server sees exactly what the spec validates (e.g. deleteBoard's
	// force flag).
	realURL := e.ts.URL + path
	if rawQuery != "" {
		realURL += "?" + rawQuery
	}
	req, err := http.NewRequest(method, realURL, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	respBody, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	if res.StatusCode != wantStatus {
		t.Fatalf("%s %s: status %d, want %d\nbody: %s", method, path, res.StatusCode, wantStatus, respBody)
	}

	// --- 2. spec routing ------------------------------------------------------
	routingReq := e.routingRequest(t, method, path, rawQuery, headers, body)
	route, pathParams, err := e.router.FindRoute(routingReq)
	if err != nil {
		t.Fatalf("%s %s: spec has no route: %v", method, path, err)
	}
	if got := route.Operation.OperationID; got != opID {
		t.Fatalf("%s %s: spec routed to %q, want %q", method, path, got, opID)
	}
	e.coverage[opID] = true
	q := routingReq.URL.Query()

	// --- 3. request validation ---------------------------------------------------
	if err := openapi3filter.ValidateRequest(ctx, &openapi3filter.RequestValidationInput{
		Request:     routingReq,
		PathParams:  pathParams,
		QueryParams: q,
		Route:       route,
		Options:     e.opts,
	}); err != nil {
		t.Fatalf("%s %s: request violates spec: %v", method, path, err)
	}

	// --- 4. response validation ----------------------------------------------------
	ri := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{
			Request:     routingReq,
			PathParams:  pathParams,
			QueryParams: q,
			Route:       route,
			Options:     e.opts,
		},
		Status:  res.StatusCode,
		Header:  res.Header,
		Options: e.opts,
	}
	if err := openapi3filter.ValidateResponse(ctx, ri.SetBodyBytes(respBody)); err != nil {
		t.Fatalf("%s %s: response violates spec (%d):\n%s", method, path, res.StatusCode, err)
	}

	if out != nil {
		if err := json.Unmarshal(respBody, out); err != nil {
			t.Fatalf("%s %s: decode body: %v", method, path, err)
		}
	}
}

// routingRequest builds the synthetic request for spec routing: same method,
// path, query and headers as the real call, but the spec's server host. The
// body bytes were already consumed by the live call, so a fresh reader is
// needed for the validator.
func (e *testEnv) routingRequest(t *testing.T, method, path, rawQuery string, headers map[string]string, body []byte) *http.Request {
	t.Helper()
	u := path
	if rawQuery != "" {
		u += "?" + rawQuery
	}
	req, err := http.NewRequest(method, specHost+u, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build routing request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

// authHeaders is the standard authenticated header set (token + agent).
func authHeaders() map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + testToken,
		"X-Agent":       testAgent,
	}
}

func TestOpenAPIContract(t *testing.T) {
	ctx := t.Context()

	// --- load and validate the spec (drift red at the source, not the edge) ---
	data, err := os.ReadFile(filepath.Join("..", "..", "openapi.json"))
	if err != nil {
		t.Fatalf("read openapi.json: %v", err)
	}
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(data)
	if err != nil {
		t.Fatalf("openapi.json does not load: %v", err)
	}
	if err := doc.Validate(ctx); err != nil {
		t.Fatalf("openapi.json fails validation: %v", err)
	}
	// The render route (M13, LIA-312) answers text/html: the pinned
	// validator ships no decoder for that media type, so the suite
	// registers one (the plain-body decoder: the body is validated as a
	// string, which is exactly what the spec's schema says).
	openapi3filter.RegisterBodyDecoder("text/html", openapi3filter.PlainBodyDecoder)
	router, err := legacy.NewRouter(doc)
	if err != nil {
		t.Fatalf("build spec router: %v", err)
	}
	e := &testEnv{
		router: router,
		// The live server enforces auth itself; the validator only needs a
		// function to call for the spec's bearerAuth requirement. The header
		// shape is checked on every call below.
		opts:     &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
		coverage: map[string]bool{},
	}

	// --- live server ------------------------------------------------------------
	srv, err := api.New(api.Config{
		// The limiters are always on (M12, LIA-162: per-IP; LIA-254:
		// per-token); the contract suite drives every spec operation
		// from one IP and one token — its subject is the wire contract,
		// not the limiters, so both capacities go large.
		RateLimit: &api.RateLimit{Capacity: 1_000_000, RefillPerMin: 1_000_000,
			TokenCapacity: 1_000_000, TokenRefillPerMin: 1_000_000},
		Database: filepath.Join(t.TempDir(), "contract.db"),
		Listen:   "127.0.0.1:0", // not dialed: Handler() is served by httptest
		Token:    testToken,
		Version:  "contract-test",
		Agent:    testAgent,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	e.ts = httptest.NewServer(srv.Handler())
	defer e.ts.Close()

	// ========================================================================
	// Public operations (no token, no liveness). /metrics is NOT public
	// (M12, LIA-164 — the token-gated ops surface): its operation carries
	// the spec's global bearerAuth, and it is checked with the token below.
	// ========================================================================

	e.check(t, "GET", "/healthz", "", nil, nil, http.StatusOK, "health", nil)
	var manifest model.Manifest
	e.check(t, "GET", "/api/v1/manifest", "", nil, nil, http.StatusOK, "manifest", &manifest)
	// The manifest is the public no-board-data surface: the server's build
	// identity plus the registered tool names (the pin: the field set the
	// doctor verb diffs, M13, LIA-346).
	if manifest.Server != "contract-test" {
		t.Fatalf("manifest server: %q, want %q", manifest.Server, "contract-test")
	}
	if len(manifest.Tools) != 37 {
		t.Fatalf("manifest tool count: %d, want 37", len(manifest.Tools))
	}
	for _, name := range manifest.Tools {
		if name == "" {
			t.Fatalf("manifest: empty tool name")
		}
	}
	e.check(t, "GET", "/metrics", "", authHeaders(), nil, http.StatusOK, "metrics", nil)
	e.check(t, "GET", "/.well-known/agent-card.json", "", nil, nil, http.StatusOK, "agentCard", nil)

	// ========================================================================
	// Boards: empty store → create → read.
	// ========================================================================

	var emptyBoards model.Page[model.Board]
	e.check(t, "GET", "/api/v1/boards", "", authHeaders(), nil, http.StatusOK, "listBoards", &emptyBoards)
	if len(emptyBoards.Items) != 0 {
		t.Fatalf("fresh store should list no boards: %+v", emptyBoards.Items)
	}

	var board model.Board
	e.check(t, "POST", "/api/v1/boards", "", authHeaders(),
		jsonBody(t, map[string]any{"name": "Build Board"}),
		http.StatusCreated, "createBoard", &board)
	const bkey = "build-board"
	if board.Key != bkey {
		t.Fatalf("board key: %q, want %q", board.Key, bkey)
	}
	e.check(t, "GET", "/api/v1/boards/"+bkey, "", authHeaders(), nil, http.StatusOK, "getBoard", nil)
	// The board health probe (LIA-465): one read with a verdict; a
	// contract-flow board is healthy (all five checks ok).
	e.check(t, "GET", "/api/v1/boards/"+bkey+"/health", "", authHeaders(), nil, http.StatusOK, "boardHealth", nil)

	// ========================================================================
	// Tasks: create three (C is blocked on A); move A and B to ready.
	// ========================================================================

	var ta, tb, tc model.Task
	e.check(t, "POST", taskURL(bkey), "", authHeaders(),
		jsonBody(t, map[string]any{"title": "Task A", "priority": 2}),
		http.StatusCreated, "createTask", &ta)
	e.check(t, "POST", taskURL(bkey), "", authHeaders(),
		jsonBody(t, map[string]any{"title": "Task B", "priority": 5}),
		http.StatusCreated, "createTask", &tb)
	e.check(t, "POST", taskURL(bkey), "", authHeaders(),
		jsonBody(t, map[string]any{"title": "Task C", "labels": []string{"contract"}, "blocked_by": []string{ta.Key}}),
		http.StatusCreated, "createTask", &tc)
	// A → ready (start → ready is legal; A has no blockers).
	e.check(t, "PATCH", taskURL(bkey, ta.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"version": ta.Version, "status": "ready"}),
		http.StatusOK, "patchTask", &ta)
	// B → ready.
	e.check(t, "PATCH", taskURL(bkey, tb.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"version": tb.Version, "status": "ready"}),
		http.StatusOK, "patchTask", &tb)

	// next: peek the best ready task (B, priority 5 > 2) without claiming.
	var next model.Task
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/tasks/next", bkey), "", authHeaders(), nil,
		http.StatusOK, "nextTask", &next)
	if next.Key != tb.Key {
		t.Fatalf("next task: %q, want %q", next.Key, tb.Key)
	}

	// ========================================================================
	// The text amend (M13, LIA-345): an unclaimed, artifact-free row amends
	// title + description through the patch route. Task E is the subject;
	// the refusal half lands on B once it is claimed below.
	// ========================================================================

	var te model.Task
	e.check(t, "POST", taskURL(bkey), "", authHeaders(),
		jsonBody(t, map[string]any{"title": "Task E", "description": "filed text"}),
		http.StatusCreated, "createTask", &te)
	teKey, teCreatedBy := te.Key, te.CreatedBy
	// Amend both fields: the spec validates the new body fields, the
	// response is the updated task (the new text, the row's identity).
	e.check(t, "PATCH", taskURL(bkey, te.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"version": te.Version,
			"title": "Task E (amended)", "description": "amended text"}),
		http.StatusOK, "patchTask", &te)
	if te.Title != "Task E (amended)" || te.Description != "amended text" {
		t.Fatalf("amend effect: title=%q desc=%q", te.Title, te.Description)
	}
	// The amendment edits text, not the row's record: key and created_by
	// survive, the version guard bumped exactly once.
	if te.Key != teKey || te.CreatedBy != teCreatedBy {
		t.Fatalf("amend moved the identity: key=%q created_by=%q (want %q / %q)",
			te.Key, te.CreatedBy, teKey, teCreatedBy)
	}
	// An empty title is a client error (400 declared on the operation →
	// spec-validated envelope); the row keeps its title.
	var errAmTitle model.ErrorEnvelope
	e.check(t, "PATCH", taskURL(bkey, te.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"version": te.Version, "title": ""}),
		http.StatusBadRequest, "patchTask", &errAmTitle)
	if errAmTitle.Error.Code != model.CodeBadRequest {
		t.Fatalf("empty title: code %s, want BAD_REQUEST", errAmTitle.Error.Code)
	}
	if te.Title != "Task E (amended)" {
		t.Fatalf("refused amend moved the title: %q", te.Title)
	}
	// An empty description clears the text (the only amendable field the
	// row may empty).
	e.check(t, "PATCH", taskURL(bkey, te.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"version": te.Version, "description": ""}),
		http.StatusOK, "patchTask", &te)
	if te.Description != "" {
		t.Fatalf("clear description: %+v", te)
	}

	// ========================================================================
	// The claim loop on A: claim (twice → idempotent), board-level claim.
	// ClaimTask returns the CALLER'S held task when it has one, so A must be
	// claimed before B is touched (one hold per agent at a time here).
	// ========================================================================

	var cr model.ClaimResult
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/claim", bkey, ta.Key), "", authHeaders(), nil,
		http.StatusOK, "claimTask", &cr)
	if cr.Held || cr.Task == nil || cr.Task.Key != ta.Key {
		t.Fatalf("first claim: %+v", &cr)
	}
	// Same task again: the heartbeat path (held=true).
	var cr2 model.ClaimResult
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/claim", bkey, ta.Key), "", authHeaders(), nil,
		http.StatusOK, "claimTask", &cr2)
	if !cr2.Held || cr2.Task == nil || cr2.Task.Key != ta.Key {
		t.Fatalf("second claim should be the heartbeat: %+v", &cr2)
	}
	var bcr model.ClaimResult
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/claim", bkey), "", authHeaders(), nil,
		http.StatusOK, "claimBoard", &bcr)
	if !bcr.Held || bcr.Task == nil || bcr.Task.Key != ta.Key {
		t.Fatalf("board claim should return the held task: %+v", &bcr)
	}

	// Re-read A: the claim heartbeats above bumped its version (each
	// TTL refresh is a mutation), so the patch below must use a fresh one.
	e.check(t, "GET", taskURL(bkey, ta.Key), "", authHeaders(), nil, http.StatusOK, "getTask", &ta)

	// The briefing pack (LIA-451): the deterministic wake context over
	// the same read surfaces — the contract flow exercises it here so
	// the coverage gate pins the operation.
	var brief model.TaskBriefing
	e.check(t, "GET", taskURL(bkey, ta.Key)+"/briefing", "", authHeaders(), nil, http.StatusOK, "taskBriefing", &brief)
	if brief.Task == nil || brief.Task.Key != ta.Key {
		t.Fatalf("briefing pack carries no task: %+v", &brief)
	}

	// The decision trace (the review-rules rollout, R1): the per-row
	// why read — pre-routing rows carry no decision, so the trace is
	// the row's event story with an absent decision (the contract flow
	// exercises the operation so the coverage gate pins it).
	var trace model.DecisionTrace
	e.check(t, "GET", taskURL(bkey, ta.Key)+"/decision-trace", "", authHeaders(), nil, http.StatusOK, "taskDecisionTrace", &trace)
	if trace.Task != ta.Key {
		t.Fatalf("decision trace names the wrong task: %q", trace.Task)
	}

	var page model.Page[model.Task]
	e.check(t, "GET", taskURL(bkey), "limit=100", authHeaders(), nil, http.StatusOK, "listTasks", &page)
	if len(page.Items) != 4 {
		t.Fatalf("task list: %d items, want 4 (A, B, C, E)", len(page.Items))
	}
	e.check(t, "GET", taskURL(bkey), "status=in_progress&limit=10", authHeaders(), nil, http.StatusOK, "listTasks", nil)

	// The cross-board union (M13, LIA-347): the wildcard is a literal
	// path segment that the spec routes through the {key} parameter;
	// the response is spec-validated as TaskPage (the extended shape:
	// the page fields + the optional skipped array). Single-board env:
	// the union is the board's own list, no skipped.
	var uunion model.TaskUnion
	e.check(t, "GET", "/api/v1/boards/*/tasks", "status=in_progress&limit=10", authHeaders(), nil, http.StatusOK, "listTasks", &uunion)
	if len(uunion.Items) == 0 {
		t.Fatalf("union: no items")
	}
	for _, it := range uunion.Items {
		if it.Board != bkey {
			t.Fatalf("union item carries board %q, want %q", it.Board, bkey)
		}
	}

	// search (LIA-249): all four tasks hold "Task" (their titles) — one
	// ranked page, spec-validated as TaskPage (the literal path segment
	// beats the {taskkey} wildcard).
	var spage model.Page[model.Task]
	e.check(t, "GET", taskURL(bkey, "search"), "q=Task", authHeaders(), nil, http.StatusOK, "searchTasks", &spage)
	if len(spage.Items) != 4 {
		t.Fatalf("search page: %d items, want 4", len(spage.Items))
	}

	// ========================================================================
	// PR facts (M10, LIA-60): A's assignee (the calling agent) sets the
	// PR identity through the patch surface, then reports observed states.
	// One event per state transition, no task mutation (pinned at the
	// engine layer); here the wire contract is the point.
	// ========================================================================

	e.check(t, "PATCH", taskURL(bkey, ta.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"version": ta.Version,
			"artifacts": []map[string]any{
				{"kind": "pr", "ref": "7"},
				{"kind": "plan", "ref": "docs/plan.md", "body": "# Plan\nstep one"}, // M13, LIA-312
			}}),
		http.StatusOK, "patchTask", &ta)
	// Artifact render (M13, LIA-312): index 1 is the plan artifact — its
	// body served as server-rendered HTML (the read-only render route).
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/artifacts/1/render", bkey, ta.Key), "", authHeaders(), nil,
		http.StatusOK, "renderArtifact", nil)
	var fact model.PRFact
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/pr-facts", bkey, ta.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"pr": "7", "state": "open"}),
		http.StatusOK, "reportPRFact", &fact)
	if fact.State != model.PRStateOpen {
		t.Fatalf("pr fact: %+v", fact)
	}
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/pr-facts", bkey, ta.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"pr": "7", "state": "merged",
			"merged_at": "2026-11-06T09:30:00Z", "merge_commit": "c0ffee1"}),
		http.StatusOK, "reportPRFact", &fact)
	if fact.State != model.PRStateMerged || fact.MergeCommit != "c0ffee1" || fact.MergedAt == nil {
		t.Fatalf("pr fact merged: %+v", fact)
	}
	// An error observation records the class, never the state.
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/pr-facts", bkey, ta.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"pr": "7", "error_class": "rate-limited"}),
		http.StatusOK, "reportPRFact", &fact)
	if fact.State != model.PRStateMerged || fact.ErrorClass != model.PRErrorRateLimited {
		t.Fatalf("pr fact error observation: %+v", fact)
	}
	// A ref that joins no artifact is refused (400, envelope spec-validated).
	var errPR model.ErrorEnvelope
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/pr-facts", bkey, ta.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"pr": "9", "state": "open"}),
		http.StatusBadRequest, "reportPRFact", &errPR)
	if errPR.Error.Code != model.CodeBadRequest {
		t.Fatalf("unknown ref: %s", errPR.Error.Code)
	}
	// The read: one fact, by PR ref.
	var facts model.Page[model.PRFact]
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/pr-facts", bkey, ta.Key), "", authHeaders(), nil,
		http.StatusOK, "listPRFacts", &facts)
	if len(facts.Items) != 1 || facts.Items[0].PR != "7" || facts.Items[0].State != model.PRStateMerged {
		t.Fatalf("pr facts: %+v", facts.Items)
	}
	// The board-wide read (M11, LIA-128): every fact on the board, each
	// carrying its owning task key (the board page joins on it).
	var boardFacts model.Page[model.PRFact]
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/pr-facts", bkey), "", authHeaders(), nil,
		http.StatusOK, "listBoardPRFacts", &boardFacts)
	if len(boardFacts.Items) != 1 || boardFacts.Items[0].Task != ta.Key || boardFacts.Items[0].PR != "7" {
		t.Fatalf("board pr facts: %+v", boardFacts.Items)
	}
	// The task filter (M10, LIA-64): the context pack's activity read over
	// the wire — only ta's events, spec-validated as the `task` parameter.
	var taskEvents model.EventsPage
	e.check(t, "GET", "/api/v1/events", "board="+bkey+"&task="+ta.Key+"&tail=20", authHeaders(), nil,
		http.StatusOK, "waitEvents", &taskEvents)
	if len(taskEvents.Items) == 0 {
		t.Fatalf("task-filtered events empty: %+v", &taskEvents)
	}
	for _, ev := range taskEvents.Items {
		if ev.Task == nil || *ev.Task != ta.Key {
			t.Fatalf("task filter leaked another task's event: %+v", ev)
		}
	}

	// ========================================================================
	// A: priority patch → done (with evidence note, active → end).
	// ========================================================================

	e.check(t, "PATCH", taskURL(bkey, ta.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"version": ta.Version, "priority": 5}),
		http.StatusOK, "patchTask", &ta)
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/done", bkey, ta.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"note": "contract evidence"}),
		http.StatusOK, "doneTask", nil)

	// ========================================================================
	// B: review actions on a non-review task → 409 conflict class. Both
	// operations declare 409 in the spec, so the error envelope is
	// spec-validated too.
	// ========================================================================

	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/approve", bkey, tb.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"note": "not in review"}),
		http.StatusConflict, "approveTask", nil)
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/reject", bkey, tb.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"note": "not in review"}),
		http.StatusConflict, "rejectTask", nil)

	// ========================================================================
	// B: claim → block (active → blocked, reason required) → unblock
	// (returns to the stored pre-block status: in_progress, claim re-armed).
	// Re-read B first: the claim bumped its version.
	// ========================================================================

	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/claim", bkey, tb.Key), "", authHeaders(), nil,
		http.StatusOK, "claimTask", nil)
	e.check(t, "GET", taskURL(bkey, tb.Key), "", authHeaders(), nil, http.StatusOK, "getTask", &tb)
	// The amend refusal (M13, LIA-345): B is now claimed (the text is
	// locked) → 409 AMEND_FORBIDDEN, declared on the operation so the
	// envelope is spec-validated too; the row is unmoved (the block patch
	// below still finds the version unchanged).
	var errAmClaimed model.ErrorEnvelope
	e.check(t, "PATCH", taskURL(bkey, tb.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"version": tb.Version, "title": "must not land"}),
		http.StatusConflict, "patchTask", &errAmClaimed)
	if errAmClaimed.Error.Code != model.CodeAmendForbidden {
		t.Fatalf("claimed amend: code %s, want AMEND_FORBIDDEN", errAmClaimed.Error.Code)
	}
	e.check(t, "PATCH", taskURL(bkey, tb.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"version": tb.Version, "status": "blocked", "note": "waiting on contract"}),
		http.StatusOK, "patchTask", &tb)
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/unblock", bkey, tb.Key), "", authHeaders(), nil,
		http.StatusOK, "unblockTask", nil)

	// ========================================================================
	// Ceiling reset (LIA-449): the operator's attempt-ceiling reset. The
	// shared token here is the operator class, so the call lands — 200 with
	// the task, and the verb changes no status (the reset event is on the
	// activity log). The spec validates the envelope.
	// ========================================================================

	var crTask model.Task
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/ceiling-reset", bkey, tb.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"note": "contract exercise: resume the row"}),
		http.StatusOK, "ceilingResetTask", &crTask)
	if crTask.Status != "in_progress" {
		t.Fatalf("ceiling-reset changed the status to %s, want in_progress (the verb touches no status)", crTask.Status)
	}

	// ========================================================================
	// Subtree bulk move (LIA-251): the batch route — 200 with the per-row
	// report (the spec validates the report shape), 404 for an unknown
	// root (spec-validated error envelope).
	// ========================================================================

	var stRoot model.Task
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks", bkey), "", authHeaders(),
		jsonBody(t, map[string]any{"title": "subtree root"}),
		http.StatusCreated, "createTask", &stRoot)
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks", bkey), "", authHeaders(),
		jsonBody(t, map[string]any{"title": "subtree child", "parent": stRoot.Key}),
		http.StatusCreated, "createTask", nil)
	var stRep model.SubtreeMoveReport
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/subtree/move", bkey, stRoot.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"status": "cancelled"}),
		http.StatusOK, "subtreeMoveTask", &stRep)
	if len(stRep.Rows) != 2 || stRep.Succeeded+stRep.Refused != 2 {
		t.Fatalf("subtree report: %+v", &stRep)
	}
	var stErr model.ErrorEnvelope
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/SUB-999/subtree/move", bkey), "", authHeaders(),
		jsonBody(t, map[string]any{"status": "cancelled"}),
		http.StatusNotFound, "subtreeMoveTask", &stErr)
	if stErr.Error.Code != model.CodeNotFound {
		t.Fatalf("subtree unknown root: code %s, want NOT_FOUND", stErr.Error.Code)
	}

	// ========================================================================
	// Release (M10, LIA-93): the assignee's voluntary release. After the
	// unblock above, B is held by contract-test with a fresh claim — the
	// held row returns to the ready pool (assignee + TTL cleared), the
	// note rides the event. A non-held row (B again, now in the pool) and
	// a terminal row (A, done) are refused with 409 FORBIDDEN_TRANSITION
	// (declared on the operation, so the envelopes are spec-validated).
	// B is re-claimed so the handover section below (which expects B held
	// by contract-test) is untouched.
	// ========================================================================

	var tbr model.Task
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/release", bkey, tb.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"note": "back to the pool"}),
		http.StatusOK, "releaseTask", &tbr)
	if tbr.Status != "ready" || tbr.Assignee != "" || tbr.ClaimExpiresAt != nil {
		t.Fatalf("release effect: %+v", tbr)
	}
	var errRel model.ErrorEnvelope
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/release", bkey, tb.Key), "", authHeaders(), nil,
		http.StatusConflict, "releaseTask", &errRel)
	if errRel.Error.Code != model.CodeForbiddenTransition {
		t.Fatalf("release of a non-held row: code %s, want FORBIDDEN_TRANSITION", errRel.Error.Code)
	}
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/release", bkey, ta.Key), "", authHeaders(), nil,
		http.StatusConflict, "releaseTask", &errRel)
	if errRel.Error.Code != model.CodeForbiddenTransition {
		t.Fatalf("release of a terminal row: code %s, want FORBIDDEN_TRANSITION", errRel.Error.Code)
	}
	var crb model.ClaimResult
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/claim", bkey, tb.Key), "", authHeaders(), nil,
		http.StatusOK, "claimTask", &crb)
	if crb.Held || crb.Task == nil || crb.Task.Key != tb.Key {
		t.Fatalf("re-claim after release: %+v", &crb)
	}

	// ========================================================================
	// Comments (mention event), workflow echo, long-poll snapshot.
	// ========================================================================

	var comment model.Comment
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/comments", bkey, tb.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"body": "contract comment", "at": "greg"}),
		http.StatusCreated, "addComment", &comment)
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/comments", bkey, tb.Key), "limit=10",
		authHeaders(), nil, http.StatusOK, "listComments", nil)

	// The failing wake on the wire (M13, LIA-348): "greg" resolves to
	// no agent in the board's roster, so the comment above also wrote a
	// mention-unresolved event naming it — and the spec's event-kind
	// enum carries the new kind (response validation would fail on a
	// missing enum entry).
	var muEvents model.EventsPage
	e.check(t, "GET", "/api/v1/events", "kind=mention-unresolved&timeout=0", authHeaders(),
		nil, http.StatusOK, "waitEvents", &muEvents)
	gregSeen := false
	for i := range muEvents.Items {
		if d, ok := muEvents.Items[i].Data.(map[string]any); ok {
			if names, _ := d["names"].([]any); len(names) == 1 && names[0] == "greg" {
				gregSeen = true
			}
		}
	}
	if !gregSeen {
		t.Fatalf("the events snapshot does not carry the greg mention-unresolved event: %d items",
			len(muEvents.Items))
	}

	// Workflow echo: set the same workflow the board was created with
	// (the engine's change-safety rules pass trivially for an identical
	// workflow; the response shape is the point).
	w1 := map[string]any{
		"statuses": []map[string]any{
			{"key": "backlog", "label": "Backlog", "role": "start"},
			{"key": "ready", "label": "Ready", "role": "ready"},
			{"key": "in_progress", "label": "In Progress", "role": "active"},
			{"key": "review", "label": "Review", "role": "review"},
			{"key": "done", "label": "Done", "role": "end", "requires_note": true},
			{"key": "blocked", "label": "Blocked", "role": "blocked"},
			{"key": "cancelled", "label": "Cancelled", "role": "end"},
		},
		"claim":  map[string]any{"from": "ready", "to": "in_progress", "ttl_min": 30, "max_held": 1},
		"review": map[string]any{"gated_by": "none"},
	}
	// The echo round-trips max_held: strict decode accepts the field, the
	// engine stores it, and the board response carries it back.
	e.check(t, "PUT", fmt.Sprintf("/api/v1/boards/%s/workflow", bkey), "", authHeaders(),
		jsonBody(t, map[string]any{"workflow": w1}),
		http.StatusOK, "setWorkflow", &board)
	if board.Workflow.Claim.MaxHeld != 1 {
		t.Fatalf("workflow echo: max_held = %d, want 1", board.Workflow.Claim.MaxHeld)
	}

	// Long-poll snapshot (timeout=0): the full log so far.
	var events model.EventsPage
	e.check(t, "GET", "/api/v1/events", "since=0&timeout=0", authHeaders(), nil,
		http.StatusOK, "waitEvents", &events)
	if len(events.Items) == 0 || events.LastSeq == 0 {
		t.Fatalf("event snapshot empty: %+v", &events)
	}

	// ========================================================================
	// Observation: who, stats, export.
	// ========================================================================

	e.check(t, "GET", "/api/v1/who", "", authHeaders(), nil, http.StatusOK, "who", nil)
	// The signed-in identity (M13, LIA-387): the shared token honors
	// X-Agent (authHeaders carries the test agent), kind is the shared class.
	e.check(t, "GET", "/api/v1/me", "", authHeaders(), nil, http.StatusOK, "me", nil)
	// The board's read-only token roster (M13, LIA-324): the union of the
	// board's agents (per-board liveness, held task) and the token inventory.
	// The creating agent has touched bkey, so the roster is non-empty and the
	// RosterItem shape is exercised by the response validation.
	var rosterPage model.RosterPage
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/roster", bkey),
		"", authHeaders(), nil, http.StatusOK, "boardRoster", &rosterPage)
	if len(rosterPage.Items) == 0 {
		t.Fatalf("board roster empty, want the creating agent: %+v", &rosterPage)
	}
	// The per-actor pending-decision window (M13, LIA-311): a pure
	// projection read, empty-page shape when no row needs a click (the
	// contract test seeds none of the four reason classes on bkey).
	var attentionPage model.Page[model.AttentionEntry]
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/attention", bkey),
		"", authHeaders(), nil, http.StatusOK, "boardAttention", &attentionPage)
	// The one-call board read (M14, LIA-611): the deterministic
	// composition of the actor's active rows, the pending-decision
	// window, the roster, and the board's counts. The deck's explicit
	// empty sections are the contract (a quiet agent gets an empty
	// deck, never null).
	var summaryDeck model.Summary
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/summary", bkey),
		"actor="+testAgent, authHeaders(), nil, http.StatusOK, "boardSummary", &summaryDeck)
	if summaryDeck.Me == nil || summaryDeck.Attention == nil || summaryDeck.Roster == nil {
		t.Fatalf("summary deck must carry explicit arrays, got: %+v", &summaryDeck)
	}
	e.check(t, "GET", "/api/v1/stats", "", authHeaders(), nil, http.StatusOK, "stats", nil)
	// The merged cross-board view (M13, LIA-347): same operation, the
	// all=1 query param; the response is spec-validated as Stats (the
	// merged-view fields boards/skipped are optional there).
	e.check(t, "GET", "/api/v1/stats", "all=1", authHeaders(), nil, http.StatusOK, "stats", nil)
	// The board digest (E3, LIA-262): the deterministic rollup over the
	// same board state the CLI verb reads, in an explicit window.
	var digestRollup digest.Rollup
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/digest", bkey),
		"since=2000-01-01T00:00:00Z&until=2100-01-01T00:00:00Z", authHeaders(), nil,
		http.StatusOK, "boardDigest", &digestRollup)
	// The board report (LIA-247): the time-series rollup over the same board
	// state, in the same explicit window.
	var reportRollup report.Report
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/report", bkey),
		"since=2000-01-01T00:00:00Z&until=2100-01-01T00:00:00Z", authHeaders(), nil,
		http.StatusOK, "boardReport", &reportRollup)
	// The natural-language question (E5, LIA-22; the intent layer, M13,
	// LIA-314): a rule-matched question answers 200 WITHOUT an LLM (the
	// rule runs the underlying read call directly) — the spec's contract
	// pin for the ask route. (what%27s = what's; + = the space.)
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/ask", bkey),
		"q=what%27s+blocked", authHeaders(), nil, http.StatusOK, "boardAsk", nil)
	e.check(t, "GET", "/api/v1/export", "board="+bkey, authHeaders(), nil, http.StatusOK, "export", nil)
	// The consistent online backup (LIA-252): the owner-gated octet-stream
	// snapshot of the whole DB — the spec's 200 declares no content
	// schema (the body is binary), so this pins status + headers only.
	e.check(t, "GET", "/api/v1/backup", "", authHeaders(), nil, http.StatusOK, "backup", nil)
	// The deployment-config read (M13, LIA-373): the effective
	// deployment layer for the operator class — here the shared token.
	// The agent-class refusal (403) is pinned in the info_test.go suite.
	var info model.Info
	e.check(t, "GET", "/api/v1/info", "", authHeaders(), nil, http.StatusOK, "info", &info)
	if info.Caller != "shared" || !info.TokenSet {
		t.Fatalf("info: caller=%q token_set=%v, want shared/true", info.Caller, info.TokenSet)
	}

	// ========================================================================
	// Per-agent tokens (M6 D3, superset): server configuration, shared
	// token only. Issue two, list them; a personal token must be refused
	// on all three routes (403 FORBIDDEN); unknown-agent revoke is 404;
	// revoke is 204.
	// ========================================================================

	var added model.TokenResult
	e.check(t, "POST", "/api/v1/agents/contract-test/token", "", authHeaders(), nil,
		http.StatusCreated, "addAgentToken", &added)
	var added2 model.TokenResult
	e.check(t, "POST", "/api/v1/agents/contract-worker/token", "", authHeaders(), nil,
		http.StatusCreated, "addAgentToken", &added2)
	var tokenPage struct {
		Items []model.TokenInfo `json:"items"`
	}
	e.check(t, "GET", "/api/v1/agents/tokens", "", authHeaders(), nil,
		http.StatusOK, "listAgentTokens", &tokenPage)
	byAgent := map[string]model.TokenInfo{}
	for _, it := range tokenPage.Items {
		byAgent[it.Agent] = it
	}
	for _, name := range []string{"contract-test", "contract-worker"} {
		if !byAgent[name].HasToken || byAgent[name].IssuedAt == nil {
			t.Fatalf("token list: %s not reported with a token: %+v", name, tokenPage.Items)
		}
	}

	// ========================================================================
	// Accounts (M12 #3, LIA-153, mode B): the operator's bootstrap
	// surface (admin side — the shared token). Create, list, revoke the
	// token (the row survives), and delete the board-less account.
	// ========================================================================

	var acct model.AccountResult
	e.check(t, "POST", "/api/v1/accounts", "", authHeaders(),
		jsonBody(t, map[string]any{"name": "contract-owner"}),
		http.StatusCreated, "createAccount", &acct)
	if acct.Name != "contract-owner" || acct.Token == "" {
		t.Fatalf("createAccount: %+v", acct)
	}
	var acctPage struct {
		Items []model.Account `json:"items"`
	}
	e.check(t, "GET", "/api/v1/accounts", "", authHeaders(), nil,
		http.StatusOK, "listAccounts", &acctPage)
	foundAcct := false
	for _, it := range acctPage.Items {
		if it.Name == "contract-owner" {
			foundAcct = true
			if !it.HasToken || len(it.Boards) != 0 {
				t.Fatalf("listAccounts: %+v", it)
			}
		}
	}
	if !foundAcct {
		t.Fatalf("listAccounts: contract-owner missing: %+v", acctPage.Items)
	}
	e.check(t, "DELETE", "/api/v1/accounts/contract-owner/token", "", authHeaders(), nil,
		http.StatusNoContent, "revokeAccountToken", nil)
	e.check(t, "DELETE", "/api/v1/accounts/contract-owner", "", authHeaders(), nil,
		http.StatusNoContent, "deleteAccount", nil)
	// Unknown account: 404 NOT_FOUND on the delete face.
	e.probe(t, "DELETE", "/api/v1/accounts/nobody", authHeaders(), nil,
		http.StatusNotFound, model.CodeNotFound)

	// ========================================================================
	// Handover (LIA-38, docs/engine-features.md): the operator hands the
	// held task B (assignee contract-test) to a named successor. Wire law:
	// 200 the successor's claim starts now (fresh TTL); 403 FORBIDDEN
	// self-handover; 409 NOTE_REQUIRED empty note; 409
	// FORBIDDEN_TRANSITION a non-active (terminal) task; 404 NOT_FOUND an
	// unknown successor. Every status is declared on the operation, so the
	// error envelopes are spec-validated too, and the asserted codes pin
	// the engine law end-to-end.
	// ========================================================================

	// The successor must be a named agent: issue its token (the roster
	// upsert).
	var addedRev model.TokenResult
	e.check(t, "POST", "/api/v1/agents/contract-reviewer/token", "", authHeaders(), nil,
		http.StatusCreated, "addAgentToken", &addedRev)

	workerHdrs := map[string]string{
		"Authorization": "Bearer " + testToken,
		"X-Agent":       "contract-worker", // the initiator: not the assignee
	}
	var tbh model.Task
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/handover", bkey, tb.Key), "", workerHdrs,
		jsonBody(t, map[string]any{
			"to":     "contract-reviewer",
			"note":   "takeover: evidence on the task; WIP on handover/T-B/contract-test",
			"branch": "handover/T-B/contract-test",
		}),
		http.StatusOK, "handoverTask", &tbh)
	if tbh.Assignee != "contract-reviewer" || tbh.Status != "in_progress" || tbh.ClaimExpiresAt == nil {
		t.Fatalf("handover effect: assignee=%q status=%s ttl=%v",
			tbh.Assignee, tbh.Status, tbh.ClaimExpiresAt)
	}
	// The successor's claim is live: its claim is the heartbeat path.
	var crh model.ClaimResult
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/claim", bkey, tb.Key), "",
		map[string]string{"Authorization": "Bearer " + testToken, "X-Agent": "contract-reviewer"},
		nil, http.StatusOK, "claimTask", &crh)
	if !crh.Held || crh.Task == nil || crh.Task.Key != tb.Key {
		t.Fatalf("successor heartbeat: %+v", &crh)
	}

	// Self-handover: the initiator (now the assignee) is refused.
	var err403 model.ErrorEnvelope
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/handover", bkey, tb.Key), "",
		map[string]string{"Authorization": "Bearer " + testToken, "X-Agent": "contract-reviewer"},
		jsonBody(t, map[string]any{"to": "contract-worker", "note": "self"}),
		http.StatusForbidden, "handoverTask", &err403)
	if err403.Error.Code != model.CodeForbidden {
		t.Fatalf("self-handover code = %s, want FORBIDDEN", err403.Error.Code)
	}
	// Empty note: the spec already rejects an empty note (minLength 1),
	// so this engine refusal is asserted on the envelope contract
	// (probe), not spec-validated.
	e.probe(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/handover", bkey, tb.Key),
		workerHdrs,
		jsonBody(t, map[string]any{"to": "contract-test", "note": ""}),
		http.StatusConflict, model.CodeNoteRequired)
	// Unknown successor.
	var err404 model.ErrorEnvelope
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/handover", bkey, tb.Key), "", workerHdrs,
		jsonBody(t, map[string]any{"to": "no-such-agent", "note": "note"}),
		http.StatusNotFound, "handoverTask", &err404)
	if err404.Error.Code != model.CodeNotFound {
		t.Fatalf("unknown-successor code = %s, want NOT_FOUND", err404.Error.Code)
	}
	// A terminal (done) task: handover applies to active-role tasks only.
	var err409t model.ErrorEnvelope
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/handover", bkey, ta.Key), "", workerHdrs,
		jsonBody(t, map[string]any{"to": "contract-test", "note": "note"}),
		http.StatusConflict, "handoverTask", &err409t)
	if err409t.Error.Code != model.CodeForbiddenTransition {
		t.Fatalf("terminal-task code = %s, want FORBIDDEN_TRANSITION", err409t.Error.Code)
	}

	// The handover event on the wire: the Event kind enum carries
	// "task-handover" (the spec's superset note names the new kind).
	var hoEvents model.EventsPage
	e.check(t, "GET", "/api/v1/events", "since=0&timeout=0", authHeaders(), nil,
		http.StatusOK, "waitEvents", &hoEvents)
	handoverSeen := false
	for i := range hoEvents.Items {
		if hoEvents.Items[i].Kind == model.EventTaskHandover {
			handoverSeen = true
		}
	}
	if !handoverSeen {
		t.Fatalf("event snapshot must carry the task-handover event: %d items", len(hoEvents.Items))
	}

	// The release on the wire: a task-moved event carrying the "release"
	// flag and the from/to pair (M10, LIA-93). No new event kind — the
	// release is the same task-moved kind the unblock precedent set.
	releaseSeen := false
	for i := range hoEvents.Items {
		ev := hoEvents.Items[i]
		if ev.Kind != model.EventTaskMoved || ev.Task == nil || *ev.Task != tb.Key {
			continue
		}
		if d, _ := ev.Data.(map[string]any); d["release"] == true && d["from"] == "in_progress" && d["to"] == "ready" {
			releaseSeen = true
		}
	}
	if !releaseSeen {
		t.Fatalf("event snapshot must carry the release task-moved event: %d items", len(hoEvents.Items))
	}

	// ========================================================================
	// Capability registry (M7 D0, superset): PATCH /api/v1/agents/{agent}.
	// Shared token only; the set is normalized server-side (trim,
	// lowercase, dedup). A personal (locked) token gets 403 (no self-
	// grant); a malformed set gets 400.
	// ========================================================================

	var capped model.Agent
	e.check(t, "PATCH", "/api/v1/agents/contract-test", "", authHeaders(),
		jsonBody(t, map[string]any{"capabilities": []string{" Go ", "go", "REVIEW"}}),
		http.StatusOK, "patchAgentCapabilities", &capped)
	if len(capped.Capabilities) != 2 || capped.Capabilities[0] != "go" || capped.Capabilities[1] != "review" {
		t.Fatalf("capabilities not normalized server-side: %v", capped.Capabilities)
	}

	// A personal (locked) token cannot manage tokens or configure agents:
	// every agent-management route 403.
	personal := map[string]string{"Authorization": "Bearer " + added2.Token}
	e.probe(t, "POST", "/api/v1/agents/someone-else/token", personal, nil,
		http.StatusForbidden, model.CodeForbidden)
	e.probe(t, "GET", "/api/v1/agents/tokens", personal, nil,
		http.StatusForbidden, model.CodeForbidden)
	e.probe(t, "DELETE", "/api/v1/agents/contract-test/token", personal, nil,
		http.StatusForbidden, model.CodeForbidden)
	e.probe(t, "PATCH", "/api/v1/agents/someone-else", personal,
		jsonBody(t, map[string]any{"capabilities": []string{"go"}}),
		http.StatusForbidden, model.CodeForbidden)

	// A malformed set (an empty token) is 400 BAD_REQUEST.
	e.probe(t, "PATCH", "/api/v1/agents/contract-test", authHeaders(),
		jsonBody(t, map[string]any{"capabilities": []string{"go", " "}}),
		http.StatusBadRequest, model.CodeBadRequest)

	// Unknown agent revoke: 404 NOT_FOUND. Revoke: 204, no body.
	e.check(t, "DELETE", "/api/v1/agents/no-such-agent/token", "", authHeaders(), nil,
		http.StatusNotFound, "revokeAgentToken", nil)
	e.check(t, "DELETE", "/api/v1/agents/contract-test/token", "", authHeaders(), nil,
		http.StatusNoContent, "revokeAgentToken", nil)
	e.check(t, "DELETE", "/api/v1/agents/contract-worker/token", "", authHeaders(), nil,
		http.StatusNoContent, "revokeAgentToken", nil)

	// ========================================================================
	// Claim on an EMPTY board: task must be null (the anyOf null branch of
	// ClaimResult).
	// ========================================================================

	var emptyBoard model.Board
	e.check(t, "POST", "/api/v1/boards", "", authHeaders(),
		jsonBody(t, map[string]any{"name": "Empty"}),
		http.StatusCreated, "createBoard", &emptyBoard)
	var emptyClaim model.ClaimResult
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/claim", emptyBoard.Key), "", authHeaders(), nil,
		http.StatusOK, "claimBoard", &emptyClaim)
	if emptyClaim.Task != nil || emptyClaim.Held {
		t.Fatalf("empty board claim: %+v", &emptyClaim)
	}

	// ========================================================================
	// Error probes: the canonical envelope on the wire (plan §18.2).
	// Unknown routes and method mismatches have no spec operation, so they
	// are asserted on status + envelope only.
	// ========================================================================

	e.probe(t, "GET", "/api/v1/definitely-not-a-route", authHeaders(), nil,
		http.StatusNotFound, model.CodeNotFound)
	e.probe(t, "DELETE", "/api/v1/boards", authHeaders(), nil,
		http.StatusMethodNotAllowed, model.CodeBadRequest)
	e.probe(t, "GET", "/api/v1/boards", map[string]string{"Authorization": "Bearer wrong"}, nil,
		http.StatusUnauthorized, model.CodeAuthRequired)
	e.probe(t, "PATCH", taskURL(bkey, tc.Key), authHeaders(),
		jsonBody(t, map[string]any{"status": "ready"}), // version missing
		http.StatusBadRequest, model.CodeBadRequest)
	e.probe(t, "GET", taskURL(bkey, "NOPE-999"), authHeaders(), nil,
		http.StatusNotFound, model.CodeNotFound)

	// ========================================================================
	// Deletion (M7 D5): the three operator verbs. Scenario state here:
	// build-board has ta (done), tb (in_progress, live claim + a comment),
	// tc (backlog, blocked by ta, never started); "empty" has no tasks.
	// Order: personal-token 403s → agent matrix (404/409/204) → task
	// matrix (409 then 204s) → board matrix (204 no-force, 409, 204
	// force) → list consistency. The event log is asserted untouched by
	// the dedicated D5 gate (deletes_test.go); I10 proves the wire.
	// ========================================================================

	// A personal token cannot delete anything: 403 on all three verbs.
	// (The tokens issued above were revoked, so mint a fresh one.)
	var addedDel model.TokenResult
	e.check(t, "POST", "/api/v1/agents/contract-test/token", "", authHeaders(), nil,
		http.StatusCreated, "addAgentToken", &addedDel)
	personalDel := map[string]string{"Authorization": "Bearer " + addedDel.Token}
	e.probe(t, "DELETE", "/api/v1/boards/"+bkey, personalDel, nil,
		http.StatusForbidden, model.CodeForbidden)
	e.probe(t, "DELETE", taskURL(bkey, tb.Key), personalDel, nil,
		http.StatusForbidden, model.CodeForbidden)
	e.probe(t, "DELETE", "/api/v1/agents/contract-test", personalDel, nil,
		http.StatusForbidden, model.CodeForbidden)

	// deleteAgent: unknown → 404; alive → 409 CONFLICT; pre-registered
	// and dead (capability setter seeds last_seen at the epoch) → 204.
	e.check(t, "DELETE", "/api/v1/agents/no-such-agent", "", authHeaders(), nil,
		http.StatusNotFound, "deleteAgent", nil)
	e.check(t, "DELETE", "/api/v1/agents/contract-test", "", authHeaders(), nil,
		http.StatusConflict, "deleteAgent", nil)
	var ghost model.Agent
	e.check(t, "PATCH", "/api/v1/agents/contract-ghost", "", authHeaders(),
		jsonBody(t, map[string]any{"capabilities": []string{"go"}}),
		http.StatusOK, "patchAgentCapabilities", &ghost)
	// Pre-registration seeds last_seen at the epoch → far outside the
	// liveness window → the delete below must succeed.
	if time.Since(ghost.LastSeen) < time.Hour {
		t.Fatalf("pre-registered agent must be dead: last_seen %s", ghost.LastSeen)
	}
	e.check(t, "DELETE", "/api/v1/agents/contract-ghost", "", authHeaders(), nil,
		http.StatusNoContent, "deleteAgent", nil)

	// deleteTask: live-claimed-with-history → 409; a fresh never-started
	// task (start status, no history) → 204; a terminal task (ta, done)
	// → 204. (tc is not used: ta's completion fired the unblock reflex,
	// which moved it to ready WITH a move event — history — so it is a
	// legitimate 409, and it stays to keep the board "live".)
	e.check(t, "DELETE", taskURL(bkey, tb.Key), "", authHeaders(), nil,
		http.StatusConflict, "deleteTask", nil)
	var td model.Task
	e.check(t, "POST", taskURL(bkey), "", authHeaders(),
		jsonBody(t, map[string]any{"title": "Task D"}),
		http.StatusCreated, "createTask", &td)
	e.check(t, "DELETE", taskURL(bkey, td.Key), "", authHeaders(), nil,
		http.StatusNoContent, "deleteTask", nil)
	e.check(t, "DELETE", taskURL(bkey, ta.Key), "", authHeaders(), nil,
		http.StatusNoContent, "deleteTask", nil)

	// ========================================================================
	// The batch write face: an ordered call list in one all-or-nothing
	// transaction. The row is created, patched, and commented by reference
	// in one batch; a stale version inside a batch refuses the WHOLE batch
	// and leaves the board untouched (the row the batch would have created
	// is absent afterwards).
	// ========================================================================
	var batchOut struct {
		Results []struct {
			Index   int    `json:"index"`
			Op      string `json:"op"`
			TaskKey string `json:"task_key"`
			Version int    `json:"version"`
		} `json:"results"`
	}
	e.check(t, "POST", "/api/v1/boards/"+bkey+"/batch", "", authHeaders(),
		jsonBody(t, map[string]any{"calls": []any{
			map[string]any{"op": "create", "spec": map[string]any{"title": "Batch Row"}},
			map[string]any{"op": "patch", "key": "$0.key", "patch": map[string]any{"labels": []string{"batch"}}, "if_version": "$0.version"},
			map[string]any{"op": "comment", "key": "$0.key", "body": "batched"},
		}}),
		http.StatusOK, "batchWrite", &batchOut)
	if len(batchOut.Results) != 3 {
		t.Fatalf("batch results: %d, want 3", len(batchOut.Results))
	}
	if batchOut.Results[0].TaskKey == "" || batchOut.Results[1].TaskKey != batchOut.Results[0].TaskKey {
		t.Fatalf("batch reference did not resolve: %+v", batchOut.Results)
	}
	var tdBatch model.Task
	e.check(t, "GET", taskURL(bkey, batchOut.Results[0].TaskKey), "", authHeaders(), nil,
		http.StatusOK, "getTask", &tdBatch)
	if len(tdBatch.Labels) != 1 || tdBatch.Labels[0] != "batch" {
		t.Fatalf("batched patch did not land: %+v", tdBatch)
	}
	// The create face's default survives the batch wire (review fix):
	// an omitted priority lands at 2 — the single-add default — never
	// at the pool bottom.
	if tdBatch.Priority != 2 {
		t.Fatalf("batch create dropped the create face's default priority: %d, want 2", tdBatch.Priority)
	}

	// The all-or-nothing law: a stale version at call 1 refuses the batch;
	// the row call 0 would have created is absent afterwards.
	e.probe(t, "POST", "/api/v1/boards/"+bkey+"/batch", authHeaders(),
		jsonBody(t, map[string]any{"calls": []any{
			map[string]any{"op": "create", "spec": map[string]any{"title": "Batch Ghost"}},
			map[string]any{"op": "patch", "key": "$0.key", "patch": map[string]any{"priority": 5}, "if_version": 99999},
		}}),
		http.StatusConflict, "VERSION_CONFLICT")
	var tasksE model.Page[model.Task]
	e.check(t, "GET", taskURL(bkey), "", authHeaders(), nil, http.StatusOK, "listTasks", &tasksE)
	for _, task := range tasksE.Items {
		if task.Title == "Batch Ghost" {
			t.Fatalf("refused batch committed its first call: %+v", task)
		}
	}

	// deleteBoard: an empty board needs no force → 204; build-board
	// still holds live tb → 409; force → 204.
	e.check(t, "DELETE", "/api/v1/boards/"+emptyBoard.Key, "", authHeaders(), nil,
		http.StatusNoContent, "deleteBoard", nil)
	e.check(t, "DELETE", "/api/v1/boards/"+bkey, "", authHeaders(), nil,
		http.StatusConflict, "deleteBoard", nil)
	e.check(t, "DELETE", "/api/v1/boards/"+bkey, "force=true", authHeaders(), nil,
		http.StatusNoContent, "deleteBoard", nil)

	// List consistency after the sweep: no boards, and the roster has
	// the ghost gone but the live contract-test still present.
	var finalBoards model.Page[model.Board]
	e.check(t, "GET", "/api/v1/boards", "", authHeaders(), nil,
		http.StatusOK, "listBoards", &finalBoards)
	if len(finalBoards.Items) != 0 {
		t.Fatalf("boards after the delete sweep: %+v", finalBoards.Items)
	}
	var finalWho model.Page[model.Agent]
	e.check(t, "GET", "/api/v1/who", "", authHeaders(), nil,
		http.StatusOK, "who", &finalWho)
	whoNames := map[string]bool{}
	for _, a := range finalWho.Items {
		whoNames[a.Name] = true
	}
	if whoNames["contract-ghost"] {
		t.Fatalf("deleted agent still in the roster: %+v", finalWho.Items)
	}
	if !whoNames[testAgent] {
		t.Fatalf("live agent %s missing from the roster: %+v", testAgent, finalWho.Items)
	}

	// ========================================================================
	// Sessions (LIA-401): one-time token entry. The shared token exchanges
	// for a session; the session then rides as the bearer (identity locked
	// at login); the listing names it by prefix; revoke kills it.
	// ========================================================================

	var sess model.Session
	sessHeaders := authHeaders()
	e.check(t, "POST", "/api/v1/sessions", "", sessHeaders, nil,
		http.StatusCreated, "createSession", &sess)
	if !strings.HasPrefix(sess.ID, "sess_") || len(sess.ID) != len("sess_")+32 {
		t.Fatalf("session id shape: %q", sess.ID)
	}
	if sess.Kind != "shared" || sess.Subject != testAgent {
		t.Fatalf("session identity: %q/%q, want %q/shared (locked at login)", sess.Subject, sess.Kind, testAgent)
	}
	// The session rides as the bearer: the request acts as the frozen
	// subject, not the header's claimant (no header at all here).
	e.check(t, "GET", "/api/v1/who", "", map[string]string{
		"Authorization": "Bearer " + sess.ID,
	}, nil, http.StatusOK, "who", nil)
	// The listing (the shared class sees every session): at least the
	// one just created, named by its short prefix, never the credential.
	var sessPage model.SessionPage
	e.check(t, "GET", "/api/v1/sessions", "", map[string]string{
		"Authorization": "Bearer " + sess.ID,
	}, nil, http.StatusOK, "listSessions", &sessPage)
	found := false
	for _, v := range sessPage.Items {
		if v.IDPrefix == sess.ID[:13] {
			found = true
		}
		if v.IDPrefix == sess.ID {
			t.Fatalf("the listing leaked the full credential: %+v", v)
		}
	}
	if !found {
		t.Fatalf("the created session missing from the listing: %+v", sessPage.Items)
	}
	// Revoke (its own subject): 204, and the next request riding it 401s.
	e.check(t, "DELETE", "/api/v1/sessions/"+sess.ID, "", map[string]string{
		"Authorization": "Bearer " + sess.ID,
	}, nil, http.StatusNoContent, "revokeSession", nil)
	e.probe(t, "GET", "/api/v1/who", map[string]string{
		"Authorization": "Bearer " + sess.ID,
	}, nil, http.StatusUnauthorized, model.CodeAuthRequired)

	// ========================================================================
	// The membership tiers (LIA-446): the management surface — the
	// upsert, the list, the removal (the mode A board: the gate is open
	// for the shared-token identity; the tier law is pinned in the
	// members route-class suite).
	// ========================================================================
	e.check(t, "PUT", fmt.Sprintf("/api/v1/boards/%s/members/contract-member", bkey), "",
		authHeaders(), jsonBody(t, map[string]any{"role": "editor"}),
		http.StatusOK, "putBoardMember", nil)
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/members", bkey), "",
		authHeaders(), nil, http.StatusOK, "listBoardMembers", nil)
	e.check(t, "DELETE", fmt.Sprintf("/api/v1/boards/%s/members/contract-member", bkey), "",
		authHeaders(), nil, http.StatusOK, "deleteBoardMember", nil)

	// ========================================================================
	// Documents (docs/product-direction.md): the board-scoped
	// document entity — the six operations end-to-end. The creating
	// agent becomes the owner (one writer); the transfer hands it to a
	// named agent; the new owner deletes (deletion is a revision). The
	// flow runs on its own board (build-board was force-deleted above).
	// ========================================================================
	var docBoard model.Board
	e.check(t, "POST", "/api/v1/boards", "", authHeaders(),
		jsonBody(t, map[string]any{"key": "doc-board", "name": "doc-board"}),
		http.StatusCreated, "createBoard", &docBoard)
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/documents", docBoard.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"title": "the doc", "body": "# hello\nbody bytes", "labels": []string{"pin"}}),
		http.StatusCreated, "createDocument", nil)
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/documents?limit=1", docBoard.Key), "", authHeaders(),
		nil, http.StatusOK, "listDocuments", nil)
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/documents?limit=1&cursor=1", docBoard.Key), "", authHeaders(),
		nil, http.StatusOK, "listDocuments", nil)
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/documents/DOC-1", docBoard.Key), "", authHeaders(),
		nil, http.StatusOK, "getDocument", nil)
	e.check(t, "PATCH", fmt.Sprintf("/api/v1/boards/%s/documents/DOC-1", docBoard.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"title": "the doc", "body": "body-v2", "note": "edit"}),
		http.StatusOK, "updateDocument", nil)
	// The search face (the task_search phrase law over title + body).
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/documents/search?q=the", docBoard.Key), "", authHeaders(),
		nil, http.StatusOK, "searchDocuments", nil)
	// Register the successor (any authenticated call touches the roster),
	// then the handover: the body's sha does not move.
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/documents", docBoard.Key), "",
		map[string]string{"Authorization": "Bearer " + testToken, "X-Agent": "contract-worker"},
		nil, http.StatusOK, "listDocuments", nil)
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/documents/DOC-1/transfer", docBoard.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"to": "contract-worker", "note": "handing the doc over"}),
		http.StatusOK, "transferDocument", nil)
	// The new owner deletes (deletion is a revision: the note is the
	// audit's why).
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/documents/DOC-1/delete", docBoard.Key), "",
		map[string]string{"Authorization": "Bearer " + testToken, "X-Agent": "contract-worker"},
		jsonBody(t, map[string]any{"note": "superseded"}),
		http.StatusOK, "deleteDocument", nil)

	// ========================================================================
	// Notes (docs/engine-features.md, LIA-748): the board-scoped note entity —
	// the two read operations end-to-end. The note has no write route on
	// any face: it is written by the board actor inside the done move's
	// transaction (the note exists iff the move exists). The flow is the
	// law — create a task, end it at the primary end, and read the note
	// that landed.
	// ========================================================================
	var noteBoard model.Board
	e.check(t, "POST", "/api/v1/boards", "", authHeaders(),
		jsonBody(t, map[string]any{"key": "note-board", "name": "note-board"}),
		http.StatusCreated, "createBoard", &noteBoard)
	var noteTask model.Task
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks", noteBoard.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"title": "the note's task"}),
		http.StatusCreated, "createTask", &noteTask)
	e.check(t, "POST", fmt.Sprintf("/api/v1/boards/%s/tasks/%s/done", noteBoard.Key, noteTask.Key), "", authHeaders(),
		jsonBody(t, map[string]any{"note": "the evidence note"}),
		http.StatusOK, "doneTask", nil)
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/notes?limit=1", noteBoard.Key), "", authHeaders(),
		nil, http.StatusOK, "listNotes", nil)
	// The list is the key source: the note's NT-<n> number rides the
	// notes sequence (a prior done elsewhere in the suite may have taken
	// NT-1), so the get uses the key the list returned (the page's only
	// item — note-board's single done task).
	var notePage model.Page[model.Note]
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/notes?limit=1", noteBoard.Key), "", authHeaders(),
		nil, http.StatusOK, "listNotes", &notePage)
	if len(notePage.Items) != 1 {
		t.Fatalf("note-board's page: %d notes, want 1: %+v", len(notePage.Items), notePage.Items)
	}
	e.check(t, "GET", fmt.Sprintf("/api/v1/boards/%s/notes/%s", noteBoard.Key, notePage.Items[0].Key), "", authHeaders(),
		nil, http.StatusOK, "getNote", nil)

	// ========================================================================
	// Coverage: EVERY operation in the spec was exercised. Adding an
	// operation to the spec without a flow step here is a CI red.
	// ========================================================================
	var missing []string
	for pathItemPath, pathItem := range doc.Paths.Map() {
		for method, op := range pathItem.Operations() {
			id := op.OperationID
			if id == "" {
				t.Fatalf("operation at %s has no operationId", pathItemPath)
			}
			if !e.coverage[id] {
				missing = append(missing, method+" "+pathItemPath+" ("+id+")")
			}
		}
	}
	if len(missing) > 0 {
		t.Fatalf("spec operations not exercised: %v", missing)
	}
}

// probe asserts a failing call: exact status, and the canonical error
// envelope (code + message) in the body — the wire contract of plan §18.2,
// independent of any spec operation.
func (e *testEnv) probe(t *testing.T, method, path string, headers map[string]string, body []byte, wantStatus int, wantCode string) {
	t.Helper()
	req, err := http.NewRequest(method, e.ts.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build probe: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode != wantStatus {
		t.Fatalf("%s %s: status %d, want %d\nbody: %s", method, path, res.StatusCode, wantStatus, data)
	}
	var env model.ErrorEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatalf("%s %s: envelope is not JSON: %v\nbody: %s", method, path, err, data)
	}
	if env.Error.Code != wantCode {
		t.Fatalf("%s %s: code %q, want %q\nbody: %s", method, path, env.Error.Code, wantCode, data)
	}
	if env.Error.Message == "" {
		t.Fatalf("%s %s: empty message in envelope", method, path)
	}
}

// --- helpers --------------------------------------------------------------------

// taskURL builds /api/v1/boards/{board}/tasks[/{key}...].
func taskURL(board string, keys ...string) string {
	u := fmt.Sprintf("/api/v1/boards/%s/tasks", board)
	for _, k := range keys {
		u += "/" + k
	}
	return u
}

// jsonBody marshals a request body for one call.
func jsonBody(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return b
}
