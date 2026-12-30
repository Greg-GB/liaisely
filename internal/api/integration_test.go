// SPDX-License-Identifier: AGPL-3.0-only

// integration_test.go — tests I1–I3 (plan §25.2): the REST wire contract,
// the auth rules, and the long-poll primitive, all over real HTTP
// (httptest) against a live server on a fresh database.
//
// These tests are SPEC-INDEPENDENT on purpose: I10 (openapi_test.go) proves
// the server conforms to openapi.json, while I1 proves the wire contract of
// plan §18 (shapes, status codes, the canonical error envelope) directly.
// If the spec and the plan ever diverge, one of the two suites goes red.
package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/digest"
	"github.com/Greg-GB/liaisely/internal/model"
)

const (
	itToken = "it-token"
	itAgent = "it-agent"
)

// itEnv is a live server on a fresh database for one test.
type itEnv struct {
	srv    *api.Server
	ts     *httptest.Server
	dbPath string // the server's database file (tests that need the raw store)
}

// newItEnv starts a server with a token (auth on) in a temp dir.
func newItEnv(t *testing.T) *itEnv {
	t.Helper()
	return newItEnvWithStrict(t, false)
}

// newItEnvWithStrict is newItEnv with the optional strict-tokens mode
// (M11 D1) toggled: the shared token authenticates the admin surface
// only, and every work route requires a per-agent (locked) token.
func newItEnvWithStrict(t *testing.T, strict bool) *itEnv {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "it.db")
	srv, err := api.New(api.Config{
		// The limiters are always on (M12, LIA-162: per-IP; LIA-254:
		// per-token); the integration suites drive many requests from
		// one IP and one token — their subject is the engine, not the
		// limiters, so both capacities go large.
		RateLimit: &api.RateLimit{Capacity: 1_000_000, RefillPerMin: 1_000_000,
			TokenCapacity: 1_000_000, TokenRefillPerMin: 1_000_000},
		Database:     dbPath,
		Listen:       "127.0.0.1:0", // not dialed: Handler() is served by httptest
		Token:        itToken,
		Version:      "it",
		Agent:        itAgent,
		StrictTokens: strict,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return &itEnv{srv: srv, ts: ts, dbPath: dbPath}
}

// itHeaders builds an authenticated header set for the given agent
// ("" omits X-Agent, for the mutation-refusal probe).
func itHeaders(agent string) map[string]string {
	h := map[string]string{"Authorization": "Bearer " + itToken}
	if agent != "" {
		h["X-Agent"] = agent
	}
	return h
}

// do performs one raw HTTP call and returns the status and body. The
// workhorse of I1–I3: no decoding, no spec — just the wire.
func (e *itEnv) do(t *testing.T, method, path string, headers map[string]string, body []byte) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rdr)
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
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	return res.StatusCode, data
}

// wantEnv asserts a failing call: exact status, the canonical error
// envelope (plan §18.2) in the body, the wanted code, and a non-empty
// message.
func wantEnv(t *testing.T, gotStatus int, data []byte, wantStatus int, wantCode string) {
	t.Helper()
	if gotStatus != wantStatus {
		t.Fatalf("status %d, want %d\nbody: %s", gotStatus, wantStatus, data)
	}
	var env model.ErrorEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatalf("envelope is not JSON: %v\nbody: %s", err, data)
	}
	if env.Error.Code != wantCode {
		t.Fatalf("code %q, want %q\nbody: %s", env.Error.Code, wantCode, data)
	}
	if env.Error.Message == "" {
		t.Fatalf("empty message in envelope\nbody: %s", data)
	}
}

// ---------------------------------------------------------------------------
// I1 — REST contract: every endpoint, shapes per §18.1, status codes, and
// the error envelope (incl. 403 NOT_ASSIGNEE and the 409 conflict class).
// ---------------------------------------------------------------------------

func TestRestContract(t *testing.T) {
	e := newItEnv(t)
	ctx := t.Context()
	_ = ctx

	// --- public endpoints (no token, no liveness) ---------------------------
	st, data := e.do(t, "GET", "/healthz", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("healthz: %d %s", st, data)
	}
	var health struct {
		OK        bool    `json:"ok"`
		Version   string  `json:"version"`
		Seq       int64   `json:"seq"`
		UptimeS   float64 `json:"uptime_s"`
		Integrity string  `json:"integrity"`
	}
	if err := json.Unmarshal(data, &health); err != nil || !health.OK || health.Version != "it" || health.Integrity != "ok" {
		t.Fatalf("healthz shape: %s", data)
	}
	// /metrics is the ops surface: token-gated (M12, LIA-164), a read
	// with no agent (no liveness stamp).
	st, data = e.do(t, "GET", "/metrics", itHeaders(""), nil)
	if st != http.StatusOK {
		t.Fatalf("metrics: %d", st)
	}

	// --- boards --------------------------------------------------------------
	// Empty store: items must be an ARRAY (not null) — the wire contract.
	st, data = e.do(t, "GET", "/api/v1/boards", itHeaders(itAgent), nil)
	var page model.Page[model.Board]
	if st != http.StatusOK || json.Unmarshal(data, &page) != nil {
		t.Fatalf("list boards: %d %s", st, data)
	}
	if page.Items == nil {
		t.Fatalf("empty board list must be an array, not null: %s", data)
	}

	// Create (face defaults: key = slug of name).
	st, data = e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "CI Board"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	if board.Key != "ci-board" || board.Workflow.Claim.TTLMin == 0 {
		t.Fatalf("board shape: %+v", board)
	}
	bkey := board.Key

	// Duplicate key → 400 with the board key in the envelope.
	st, data = e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "CI Board"}))
	wantEnv(t, st, data, http.StatusBadRequest, model.CodeBadRequest)

	// Missing name → 400.
	st, data = e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent), jsonBody(t, map[string]any{}))
	wantEnv(t, st, data, http.StatusBadRequest, model.CodeBadRequest)

	// Unknown board → 404.
	st, data = e.do(t, "GET", "/api/v1/boards/nope", itHeaders(itAgent), nil)
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)

	// Workflow echo: set the board's own workflow back (shape check).
	st, data = e.do(t, "PUT", "/api/v1/boards/"+bkey+"/workflow", itHeaders(itAgent),
		jsonBody(t, map[string]any{"workflow": board.Workflow}))
	var board2 model.Board
	if st != http.StatusOK || json.Unmarshal(data, &board2) != nil {
		t.Fatalf("workflow echo: %d %s", st, data)
	}
	if board2.Workflow.Claim.From != board.Workflow.Claim.From {
		t.Fatalf("workflow changed on echo: %+v", board2.Workflow)
	}

	// --- tasks ----------------------------------------------------------------
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks", itHeaders(itAgent),
		jsonBody(t, map[string]any{"title": "A", "priority": 3}))
	var ta model.Task
	if st != http.StatusCreated || json.Unmarshal(data, &ta) != nil {
		t.Fatalf("create task: %d %s", st, data)
	}
	if ta.Status != "backlog" || ta.Version != 1 || ta.CreatedBy != itAgent {
		t.Fatalf("task A shape: %+v", ta)
	}
	if ta.Labels == nil {
		t.Fatalf("labels must be an array, not null: %s", data)
	}

	// Missing title → 400.
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks", itHeaders(itAgent), jsonBody(t, map[string]any{}))
	wantEnv(t, st, data, http.StatusBadRequest, model.CodeBadRequest)

	// Unknown task → 404.
	st, data = e.do(t, "GET", "/api/v1/boards/"+bkey+"/tasks/NOPE-1", itHeaders(itAgent), nil)
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)

	// List: the created task is there.
	st, data = e.do(t, "GET", "/api/v1/boards/"+bkey+"/tasks?limit=10", itHeaders(itAgent), nil)
	var tp model.Page[model.Task]
	if st != http.StatusOK || json.Unmarshal(data, &tp) != nil || len(tp.Items) != 1 {
		t.Fatalf("list tasks: %d %s", st, data)
	}
	// Filter: nothing in ready yet.
	st, data = e.do(t, "GET", "/api/v1/boards/"+bkey+"/tasks?status=ready", itHeaders(itAgent), nil)
	if st != http.StatusOK || json.Unmarshal(data, &tp) != nil || len(tp.Items) != 0 {
		t.Fatalf("list tasks (ready): %d %s", st, data)
	}

	// --- optimistic concurrency ------------------------------------------------
	// Patch without a version → 400.
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+bkey+"/tasks/"+ta.Key, itHeaders(itAgent),
		jsonBody(t, map[string]any{"status": "ready"}))
	wantEnv(t, st, data, http.StatusBadRequest, model.CodeBadRequest)

	// Stale version → 409 VERSION_CONFLICT.
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+bkey+"/tasks/"+ta.Key, itHeaders(itAgent),
		jsonBody(t, map[string]any{"version": 999, "status": "ready"}))
	wantEnv(t, st, data, http.StatusConflict, model.CodeVersionConflict)

	// A → ready (legal: start → ready, no blockers).
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+bkey+"/tasks/"+ta.Key, itHeaders(itAgent),
		jsonBody(t, map[string]any{"version": ta.Version, "status": "ready"}))
	if st != http.StatusOK || json.Unmarshal(data, &ta) != nil || ta.Status != "ready" {
		t.Fatalf("move A to ready: %d %s", st, data)
	}
	// The old version is now stale again.
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+bkey+"/tasks/"+ta.Key, itHeaders(itAgent),
		jsonBody(t, map[string]any{"version": 1, "priority": 4}))
	wantEnv(t, st, data, http.StatusConflict, model.CodeVersionConflict)

	// next: peek the best ready task (A).
	st, data = e.do(t, "GET", "/api/v1/boards/"+bkey+"/tasks/next", itHeaders(itAgent), nil)
	if st != http.StatusOK || json.Unmarshal(data, &ta) != nil || ta.Status != "ready" {
		t.Fatalf("next: %d %s", st, data)
	}

	// --- the claim loop -----------------------------------------------------
	// A → claimed by it-agent (ready → in_progress, TTL set).
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks/"+ta.Key+"/claim", itHeaders(itAgent), nil)
	var cr model.ClaimResult
	if st != http.StatusOK || json.Unmarshal(data, &cr) != nil {
		t.Fatalf("claim A: %d %s", st, data)
	}
	if cr.Held || cr.Task == nil || cr.Task.Status != "in_progress" || cr.Task.ClaimExpiresAt == nil {
		t.Fatalf("claim A result: %+v", cr)
	}
	// Second claim: heartbeat (idempotent).
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks/"+ta.Key+"/claim", itHeaders(itAgent), nil)
	if st != http.StatusOK || json.Unmarshal(data, &cr) != nil || !cr.Held {
		t.Fatalf("re-claim A: %d %s", st, data)
	}

	// --- the review gate: 403 NOT_ASSIGNEE and the 409 class -------------------
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks", itHeaders(itAgent),
		jsonBody(t, map[string]any{"title": "B", "reviewer": "rev"}))
	var tb model.Task
	if st != http.StatusCreated || json.Unmarshal(data, &tb) != nil {
		t.Fatalf("create task B: %d %s", st, data)
	}
	// B → ready, then claimed by a DIFFERENT agent (worker2): one agent holds
	// at a time is not a rule here — the claim is per task.
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+bkey+"/tasks/"+tb.Key, itHeaders(itAgent),
		jsonBody(t, map[string]any{"version": tb.Version, "status": "ready"}))
	if st != http.StatusOK || json.Unmarshal(data, &tb) != nil {
		t.Fatalf("move B to ready: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks/"+tb.Key+"/claim", itHeaders("worker2"), nil)
	if st != http.StatusOK || json.Unmarshal(data, &cr) != nil || cr.Task == nil || cr.Task.Assignee != "worker2" {
		t.Fatalf("claim B as worker2: %d %s", st, data)
	}
	// worker2 → review (active → review is legal).
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+bkey+"/tasks/"+tb.Key, itHeaders("worker2"),
		jsonBody(t, map[string]any{"version": cr.Task.Version, "status": "review"}))
	if st != http.StatusOK || json.Unmarshal(data, &tb) != nil || tb.Status != "review" {
		t.Fatalf("move B to review: %d %s", st, data)
	}
	// Approve by a NON-reviewer → 403 NOT_ASSIGNEE.
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks/"+tb.Key+"/approve", itHeaders("someone-else"),
		jsonBody(t, map[string]any{"note": "looks good"}))
	wantEnv(t, st, data, http.StatusForbidden, model.CodeNotAssignee)
	// Approve by the reviewer → 200: B is done (end).
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks/"+tb.Key+"/approve", itHeaders("rev"),
		jsonBody(t, map[string]any{"note": "looks good"}))
	if st != http.StatusOK || json.Unmarshal(data, &tb) != nil || tb.Status != "done" {
		t.Fatalf("approve B: %d %s", st, data)
	}

	// --- the 409 conflict class, the rest ---------------------------------------
	// done without a note on a note-required end status → NOTE_REQUIRED.
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks", itHeaders(itAgent),
		jsonBody(t, map[string]any{"title": "C"}))
	var tc model.Task
	if st != http.StatusCreated || json.Unmarshal(data, &tc) != nil {
		t.Fatalf("create task C: %d %s", st, data)
	}
	e.do(t, "PATCH", "/api/v1/boards/"+bkey+"/tasks/"+tc.Key, itHeaders(itAgent),
		jsonBody(t, map[string]any{"version": tc.Version, "status": "ready"}))
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks/"+tc.Key+"/claim", itHeaders("worker3"), nil)
	if st != http.StatusOK || json.Unmarshal(data, &cr) != nil || cr.Task == nil {
		t.Fatalf("claim C: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks/"+tc.Key+"/done", itHeaders("worker3"), nil)
	wantEnv(t, st, data, http.StatusConflict, model.CodeNoteRequired)

	// Claim a task in the start role → NOT_READY. A FRESH agent: the
	// keyed law answers for the NAMED row — a fresh agent's claim of D
	// reaches the ready-role check and refuses NOT_READY (an agent that
	// already holds a row would refuse at the cap instead).
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks", itHeaders(itAgent),
		jsonBody(t, map[string]any{"title": "D"}))
	var td model.Task
	if st != http.StatusCreated || json.Unmarshal(data, &td) != nil {
		t.Fatalf("create task D: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks/"+td.Key+"/claim", itHeaders("worker4"), nil)
	wantEnv(t, st, data, http.StatusConflict, model.CodeNotReady)

	// Forbidden transition: a task cannot go back to the start role.
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+bkey+"/tasks/"+td.Key, itHeaders(itAgent),
		jsonBody(t, map[string]any{"version": td.Version, "status": "backlog"}))
	wantEnv(t, st, data, http.StatusConflict, model.CodeForbiddenTransition)

	// An empty board: next → 404; board claim → 200 with task null.
	st, data = e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent), jsonBody(t, map[string]any{"name": "Quiet"}))
	var quiet model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &quiet) != nil {
		t.Fatalf("create quiet board: %d %s", st, data)
	}
	st, data = e.do(t, "GET", "/api/v1/boards/"+quiet.Key+"/tasks/next", itHeaders(itAgent), nil)
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)
	st, data = e.do(t, "POST", "/api/v1/boards/"+quiet.Key+"/claim", itHeaders(itAgent), nil)
	if st != http.StatusOK || json.Unmarshal(data, &cr) != nil {
		t.Fatalf("claim empty board: %d %s", st, data)
	}
	if cr.Task != nil || cr.Held {
		t.Fatalf("empty board claim must be {task:null, held:false}: %+v", cr)
	}

	// The label filter (M12, LIA-246) on the board-level claim face:
	// ?label= narrows the selection to labelled ready rows; a label no
	// row carries is the same {task:null} as the empty board (a 200,
	// not a 4xx), and the unfiltered claim is byte-for-byte unchanged.
	st, data = e.do(t, "POST", "/api/v1/boards/"+quiet.Key+"/tasks", itHeaders(itAgent),
		jsonBody(t, map[string]any{"title": "Labelled", "labels": []string{"ops"}}))
	var tl model.Task
	if st != http.StatusCreated || json.Unmarshal(data, &tl) != nil {
		t.Fatalf("create labelled task: %d %s", st, data)
	}
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+quiet.Key+"/tasks/"+tl.Key, itHeaders(itAgent),
		jsonBody(t, map[string]any{"version": tl.Version, "status": "ready"}))
	if st != http.StatusOK || json.Unmarshal(data, &tl) != nil {
		t.Fatalf("move labelled task to ready: %d %s", st, data)
	}
	// A label no row carries: the same envelope as the empty board.
	st, data = e.do(t, "POST", "/api/v1/boards/"+quiet.Key+"/claim?label=nomatch", itHeaders("it-quiet"), nil)
	if st != http.StatusOK || json.Unmarshal(data, &cr) != nil {
		t.Fatalf("labelled claim, no match: %d %s", st, data)
	}
	if cr.Task != nil || cr.Held {
		t.Fatalf("no labelled match must be {task:null, held:false}: %+v", cr)
	}
	// The labelled match: the labelled row is claimed, TTL set.
	st, data = e.do(t, "POST", "/api/v1/boards/"+quiet.Key+"/claim?label=ops", itHeaders("it-quiet"), nil)
	if st != http.StatusOK || json.Unmarshal(data, &cr) != nil {
		t.Fatalf("labelled claim: %d %s", st, data)
	}
	if cr.Task == nil || cr.Task.Key != tl.Key || cr.Task.ClaimExpiresAt == nil {
		t.Fatalf("labelled claim must take the labelled row: %+v", cr)
	}
	// The unfiltered claim is unchanged: it claims whatever is best in
	// the ready role, labels or not.
	st, data = e.do(t, "POST", "/api/v1/boards/"+quiet.Key+"/tasks", itHeaders(itAgent),
		jsonBody(t, map[string]any{"title": "Unlabelled"}))
	var tu model.Task
	if st != http.StatusCreated || json.Unmarshal(data, &tu) != nil {
		t.Fatalf("create unlabelled task: %d %s", st, data)
	}
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+quiet.Key+"/tasks/"+tu.Key, itHeaders(itAgent),
		jsonBody(t, map[string]any{"version": tu.Version, "status": "ready"}))
	if st != http.StatusOK || json.Unmarshal(data, &tu) != nil {
		t.Fatalf("move unlabelled task to ready: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+quiet.Key+"/claim", itHeaders("it-quiet2"), nil)
	if st != http.StatusOK || json.Unmarshal(data, &cr) != nil {
		t.Fatalf("unfiltered claim on the quiet board: %d %s", st, data)
	}
	if cr.Task == nil || cr.Task.Key != tu.Key {
		t.Fatalf("unfiltered claim must take the unlabelled ready row: %+v", cr)
	}

	// --- comments (mention event) -------------------------------------------------
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks/"+ta.Key+"/comments", itHeaders(itAgent),
		jsonBody(t, map[string]any{"body": "ping @greg", "at": "greg"}))
	var comment model.Comment
	if st != http.StatusCreated || json.Unmarshal(data, &comment) != nil {
		t.Fatalf("add comment: %d %s", st, data)
	}
	if comment.Task != ta.Key || comment.Author != itAgent {
		t.Fatalf("comment shape: %+v", comment)
	}
	st, data = e.do(t, "GET", "/api/v1/boards/"+bkey+"/tasks/"+ta.Key+"/comments?limit=5", itHeaders(itAgent), nil)
	var cp model.Page[model.Comment]
	if st != http.StatusOK || json.Unmarshal(data, &cp) != nil || len(cp.Items) != 1 {
		t.Fatalf("list comments: %d %s", st, data)
	}

	// --- observation ----------------------------------------------------------------
	st, data = e.do(t, "GET", "/api/v1/who", itHeaders(itAgent), nil)
	var ap model.Page[model.Agent]
	if st != http.StatusOK || json.Unmarshal(data, &ap) != nil || len(ap.Items) == 0 {
		t.Fatalf("who: %d %s", st, data)
	}
	found := false
	for _, a := range ap.Items {
		if a.Name == itAgent {
			found = a.Alive
		}
	}
	if !found {
		t.Fatalf("it-agent must be alive in the roster: %+v", ap.Items)
	}
	st, data = e.do(t, "GET", "/api/v1/stats", itHeaders(itAgent), nil)
	var stats model.Stats
	if st != http.StatusOK || json.Unmarshal(data, &stats) != nil {
		t.Fatalf("stats: %d %s", st, data)
	}
	if stats.LastSeq == 0 {
		t.Fatalf("stats.last_seq must be > 0: %+v", stats)
	}
	st, data = e.do(t, "GET", "/api/v1/export?board="+bkey, itHeaders(itAgent), nil)
	var exp model.Export
	if st != http.StatusOK || json.Unmarshal(data, &exp) != nil {
		t.Fatalf("export: %d %s", st, data)
	}
	if len(exp.Tasks) != 4 || len(exp.Agents) == 0 || exp.LastSeq == 0 {
		t.Fatalf("export shape: tasks=%d agents=%d last_seq=%d", len(exp.Tasks), len(exp.Agents), exp.LastSeq)
	}

	// --- the error envelope on an unknown route (the fallback path) --------------
	st, data = e.do(t, "GET", "/api/v1/definitely-not-here", itHeaders(itAgent), nil)
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)
}

// ---------------------------------------------------------------------------
// I2 — auth: token enforcement, the X-Agent mutation rule, and the
// non-loopback startup refusal (plan §21).
// ---------------------------------------------------------------------------

func TestAuthRules(t *testing.T) {
	e := newItEnv(t)

	// Wrong token → 401 AUTH_REQUIRED.
	st, data := e.do(t, "GET", "/api/v1/boards", map[string]string{
		"Authorization": "Bearer wrong", "X-Agent": itAgent,
	}, nil)
	wantEnv(t, st, data, http.StatusUnauthorized, model.CodeAuthRequired)

	// Missing token → 401.
	st, data = e.do(t, "GET", "/api/v1/boards", map[string]string{"X-Agent": itAgent}, nil)
	wantEnv(t, st, data, http.StatusUnauthorized, model.CodeAuthRequired)

	// Malformed scheme → 401.
	st, data = e.do(t, "GET", "/api/v1/boards", map[string]string{
		"Authorization": "Basic abc", "X-Agent": itAgent,
	}, nil)
	wantEnv(t, st, data, http.StatusUnauthorized, model.CodeAuthRequired)

	// A mutation without X-Agent is refused even with a valid token:
	// the audit trail must be stamped per call.
	st, data = e.do(t, "POST", "/api/v1/boards", map[string]string{"Authorization": "Bearer " + itToken},
		jsonBody(t, map[string]any{"name": "No Actor"}))
	wantEnv(t, st, data, http.StatusUnauthorized, model.CodeAuthRequired)

	// The same mutation WITH an agent goes through.
	st, data = e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "With Actor"}))
	if st != http.StatusCreated {
		t.Fatalf("create with agent: %d %s", st, data)
	}

	// A read may omit X-Agent.
	st, _ = e.do(t, "GET", "/api/v1/boards", map[string]string{"Authorization": "Bearer " + itToken}, nil)
	if st != http.StatusOK {
		t.Fatalf("read without agent must pass: %d", st)
	}

	// Public endpoints never need a token. /metrics is NOT public
	// (M12, LIA-164) — it is the token-gated ops surface.
	for _, p := range []string{"/healthz", "/.well-known/agent-card.json"} {
		if st, _ := e.do(t, "GET", p, nil, nil); st != http.StatusOK {
			t.Fatalf("public %s: %d", p, st)
		}
	}
	// /metrics: refused without a token, served with one.
	if st, data := e.do(t, "GET", "/metrics", nil, nil); st != http.StatusUnauthorized {
		t.Fatalf("metrics without token: %d %s, want 401", st, data)
	}
	if st, _ := e.do(t, "GET", "/metrics", itHeaders(""), nil); st != http.StatusOK {
		t.Fatalf("metrics with token: %d", st)
	}
}

// TestNonLoopbackRefusal asserts the §21 startup rule: a non-loopback
// listen address without a token is refused before the store is opened.
func TestNonLoopbackRefusal(t *testing.T) {
	tmp := t.TempDir()
	// No token, non-loopback: must refuse (and not create the DB file).
	_, err := api.New(api.Config{
		Database: filepath.Join(tmp, "nobody.db"),
		Listen:   "0.0.0.0:8790",
		Token:    "",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil {
		t.Fatal("non-loopback listen without a token must be refused")
	}
	// Same listen address WITH a token: allowed.
	srv, err := api.New(api.Config{
		Database: filepath.Join(tmp, "ok.db"),
		Listen:   "0.0.0.0:8790",
		Token:    "it-token",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("non-loopback listen with a token must be allowed: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// ---------------------------------------------------------------------------
// I3 — the long-poll: since replays, a new event wakes the waiter, a
// timeout is a success with empty items, and batches are capped at 200.
// ---------------------------------------------------------------------------

func TestLongPoll(t *testing.T) {
	e := newItEnv(t)

	// Seed: board + 3 tasks → seqs 1..4.
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "Poll Board"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	bkey := board.Key
	for i := 0; i < 3; i++ {
		st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks", itHeaders(itAgent),
			jsonBody(t, map[string]any{"title": "T"}))
		if st != http.StatusCreated {
			t.Fatalf("create task %d: %d %s", i, st, data)
		}
	}

	// 1. since=N replays only seq > N.
	st, data = e.do(t, "GET", "/api/v1/events?since=2&timeout=0&board="+bkey, itHeaders(itAgent), nil)
	var ep model.EventsPage
	if st != http.StatusOK || json.Unmarshal(data, &ep) != nil {
		t.Fatalf("events since=2: %d %s", st, data)
	}
	if len(ep.Items) != 2 || ep.Items[0].Seq != 3 || ep.Items[1].Seq != 4 || ep.LastSeq != 4 {
		t.Fatalf("since=2 must replay seqs 3..4 only: %+v", ep)
	}

	// 2. Timeout: no new events → held for the wait, then empty items +
	//    the current last_seq.
	start := time.Now()
	st, data = e.do(t, "GET", "/api/v1/events?since=4&timeout=1&board="+bkey, itHeaders(itAgent), nil)
	if st != http.StatusOK || json.Unmarshal(data, &ep) != nil {
		t.Fatalf("events timeout: %d %s", st, data)
	}
	if len(ep.Items) != 0 || ep.LastSeq != 4 {
		t.Fatalf("timeout must return empty items + last_seq: %+v", ep)
	}
	if waited := time.Since(start); waited < 900*time.Millisecond {
		t.Fatalf("the waiter was not held for the timeout: %v", waited)
	}

	// 3. A new event wakes the waiter before the timeout. The waiter runs
	// in a goroutine and reports over the channel: t.Fatalf may only be
	// called from the test's own goroutine, so failures cross the channel.
	type wakeResult struct {
		page   model.EventsPage
		waited time.Duration
		err    error
	}
	wakeCh := make(chan wakeResult, 1)
	go func() {
		start := time.Now()
		st, data := e.do(t, "GET", "/api/v1/events?since=4&timeout=10&board="+bkey, itHeaders(itAgent), nil)
		var ep model.EventsPage
		err := error(nil)
		if st != http.StatusOK {
			err = fmt.Errorf("status %d: %s", st, data)
		} else if err = json.Unmarshal(data, &ep); err != nil {
			err = fmt.Errorf("decode: %w", err)
		}
		wakeCh <- wakeResult{page: ep, waited: time.Since(start), err: err}
	}()
	time.Sleep(250 * time.Millisecond) // let the waiter park
	st, data = e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks/"+firstTaskKey(t, e, bkey)+"/comments",
		itHeaders(itAgent), jsonBody(t, map[string]any{"body": "wake up"}))
	if st != http.StatusCreated {
		t.Fatalf("comment: %d %s", st, data)
	}
	w := <-wakeCh
	if w.err != nil {
		t.Fatalf("waiter: %v", w.err)
	}
	if w.waited >= 8*time.Second {
		t.Fatalf("the waiter was not woken by the new event (waited %v)", w.waited)
	}
	if len(w.page.Items) != 1 || w.page.Items[0].Kind != model.EventCommented {
		t.Fatalf("woken by the wrong event: %+v", w.page.Items)
	}

	// 4. Batch cap: 211 events, batched at 200.
	st, data = e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "Bulk"}))
	var bulk model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &bulk) != nil {
		t.Fatalf("create bulk board: %d %s", st, data)
	}
	for i := 0; i < 210; i++ {
		st, data = e.do(t, "POST", "/api/v1/boards/"+bulk.Key+"/tasks", itHeaders(itAgent),
			jsonBody(t, map[string]any{"title": "B"}))
		if st != http.StatusCreated {
			t.Fatalf("bulk task %d: %d %s", i, st, data)
		}
	}
	st, data = e.do(t, "GET", "/api/v1/events?since=0&timeout=0&board="+bulk.Key, itHeaders(itAgent), nil)
	if st != http.StatusOK || json.Unmarshal(data, &ep) != nil {
		t.Fatalf("bulk events: %d %s", st, data)
	}
	if len(ep.Items) != 200 {
		t.Fatalf("batch must be capped at 200: got %d", len(ep.Items))
	}
	// last_seq is the GLOBAL activity position (store.LastSeq): this test
	// has 5 events on the poll board (board + 3 tasks + the wake comment)
	// plus the bulk board's 211 (board + 210 tasks) → 216.
	if ep.LastSeq != 216 {
		t.Fatalf("last_seq: %d, want 216", ep.LastSeq)
	}
}

// firstTaskKey lists the board's tasks and returns the first key (the
// long-poll wake test needs a task to comment on).
func firstTaskKey(t *testing.T, e *itEnv, board string) string {
	t.Helper()
	st, data := e.do(t, "GET", "/api/v1/boards/"+board+"/tasks?limit=1", itHeaders(itAgent), nil)
	var tp model.Page[model.Task]
	if st != http.StatusOK || json.Unmarshal(data, &tp) != nil || len(tp.Items) != 1 {
		t.Fatalf("first task: %d %s", st, data)
	}
	return tp.Items[0].Key
}

// TestRejectedMutation401NoEvent — LIA-264: a refusal at the auth layer
// (401) never reaches the engine, so it writes no mutation-rejected
// event: the durable log records attempts the board actually considered.
func TestRejectedMutation401NoEvent(t *testing.T) {
	e := newItEnv(t)

	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "Auth Board"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks", itHeaders(itAgent),
		jsonBody(t, map[string]any{"title": "A"}))
	if st != http.StatusCreated {
		t.Fatalf("create task: %d %s", st, data)
	}

	// No bearer at all: refused before the engine sees the mutation.
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+board.Key+"/tasks/"+board.Key+"-1", nil,
		jsonBody(t, map[string]any{"status": "ready"}))
	if st != http.StatusUnauthorized {
		t.Fatalf("unauthenticated move: want 401, got %d %s", st, data)
	}

	st, data = e.do(t, "GET", "/api/v1/events?board="+board.Key, itHeaders(itAgent), nil)
	var evs struct {
		Items []model.Event `json:"items"`
	}
	if st != http.StatusOK || json.Unmarshal(data, &evs) != nil {
		t.Fatalf("list events: %d %s", st, data)
	}
	for _, ev := range evs.Items {
		if ev.Kind == model.EventMutationRejected {
			t.Fatalf("401 refusal wrote a mutation-rejected event: %+v", ev)
		}
	}
}

// TestListFields — the fields parameter (LIA-261): a projected list
// carries exactly the requested keys; an unknown or empty name is a 400
// (the contract law); the no-parameter path is unchanged.
func TestListFields(t *testing.T) {
	e := newItEnv(t)

	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "Fields Board"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/"+board.Key+"/tasks", itHeaders(itAgent),
		jsonBody(t, map[string]any{"title": "A"}))
	if st != http.StatusCreated {
		t.Fatalf("create task: %d %s", st, data)
	}

	// Projected: exactly the requested keys, nothing else.
	st, data = e.do(t, "GET", "/api/v1/boards/"+board.Key+"/tasks?fields=key,status", itHeaders(itAgent), nil)
	var proj struct {
		Items []map[string]any `json:"items"`
	}
	if st != http.StatusOK || json.Unmarshal(data, &proj) != nil || len(proj.Items) != 1 {
		t.Fatalf("projected list: %d %s", st, data)
	}
	item := proj.Items[0]
	if len(item) != 2 || item["status"] != "backlog" {
		t.Fatalf("projected item = %+v", item)
	}
	if _, ok := item["title"]; ok {
		t.Fatalf("unrequested field leaked: %+v", item)
	}

	// Unknown field → 400 (the contract law).
	st, data = e.do(t, "GET", "/api/v1/boards/"+board.Key+"/tasks?fields=nope", itHeaders(itAgent), nil)
	wantEnv(t, st, data, http.StatusBadRequest, model.CodeBadRequest)

	// Empty name → 400.
	st, data = e.do(t, "GET", "/api/v1/boards/"+board.Key+"/tasks?fields=key,,status", itHeaders(itAgent), nil)
	wantEnv(t, st, data, http.StatusBadRequest, model.CodeBadRequest)

	// The whole wire set projects cleanly; the item carries the always-
	// present wire fields (the 18 the spec requires of a Task).
	all := "id,key,board,title,description,status,priority,assignee,reviewer,labels,artifacts,paths,parent,blocked_by,blocked_status,blocked_reason,attention_reason,attention_since,claim_expires_at,awaiting_merge_since,last_gate_refusal,created_by,updated_by,a2a_id,created_at,updated_at,version"
	st, data = e.do(t, "GET", "/api/v1/boards/"+board.Key+"/tasks?fields="+all, itHeaders(itAgent), nil)
	if st != http.StatusOK || json.Unmarshal(data, &proj) != nil || len(proj.Items) != 1 {
		t.Fatalf("full-set projection: %d %s", st, data)
	}
	if got := len(proj.Items[0]); got != 18 {
		t.Fatalf("full-set item keys = %d, want 18 (the always-present wire fields): %+v", got, proj.Items[0])
	}
}

// TestBoardDigestMatchesCompose — the digest route (E3, LIA-262): the
// wire rollup equals the pure Compose over the same board state and
// the same (explicit) window. The route takes the window from the
// query, so the test pins both ends far apart: every event lands in
// the window, on both sides, deterministically.
func TestBoardDigestMatchesCompose(t *testing.T) {
	e := newItEnv(t)

	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "Digest Board"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	h := itHeaders(itAgent)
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
	// One task moves to ready: the by_status split is non-trivial.
	st, data = e.do(t, "PATCH", "/api/v1/boards/"+board.Key+"/tasks/"+first.Key, h,
		jsonBody(t, map[string]any{"status": "ready", "version": first.Version}))
	if st != http.StatusOK {
		t.Fatalf("move task: %d %s", st, data)
	}

	// The route: explicit window, both ends far apart.
	const wq = "?since=2000-01-01T00:00:00Z&until=2100-01-01T00:00:00Z"
	st, data = e.do(t, "GET", "/api/v1/boards/"+board.Key+"/digest"+wq, h, nil)
	var got digest.Rollup
	if st != http.StatusOK || json.Unmarshal(data, &got) != nil {
		t.Fatalf("digest route: %d %s", st, data)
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
	want := digest.Compose(board.Key, fresh.Workflow, tasks.Items, evs.Items, digest.Window{Since: &t0, Until: t1})

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rollup mismatch:\nroute:   %+v\ncompose: %+v", got, want)
	}
	// Sanity: the split is what the fixture implies.
	if got.ByStatus["ready"] != 1 || got.ByStatus["backlog"] != 1 {
		t.Fatalf("by_status = %v", got.ByStatus)
	}
	if got.Created != 2 {
		t.Fatalf("created = %d, want 2", got.Created)
	}

	// The error law: a bad window instant is a 400, a missing board a 404.
	for q, want := range map[string]int{
		"?since=not-a-time":                         http.StatusBadRequest,
		"?until=not-a-time":                         http.StatusBadRequest,
		"?since=2020-01-01T00:00:00Z&until=garbage": http.StatusBadRequest,
	} {
		st, _ = e.do(t, "GET", "/api/v1/boards/"+board.Key+"/digest"+q, h, nil)
		if st != want {
			t.Fatalf("digest %q: status %d, want %d", q, st, want)
		}
	}
	st, _ = e.do(t, "GET", "/api/v1/boards/no-such-board-xyz123/digest", h, nil)
	if st != http.StatusNotFound {
		t.Fatalf("digest missing board: status %d, want 404", st)
	}
}
