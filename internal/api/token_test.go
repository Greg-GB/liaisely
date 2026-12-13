// SPDX-License-Identifier: AGPL-3.0-only

// token_test.go — the D3 auth gate (plan M6 §5), over real HTTP:
//
//   - per-agent token locks identity: X-Agent is ignored, so a token
//     presented with a different X-Agent still acts as the owner
//     (impersonation refused at the auth layer)
//   - shared token behavior unchanged: X-Agent honored exactly as before
//   - regression: who/stats/log are identical with a personal token
//     issued and with none (token management touches no board state)
//   - the add/list/revoke cycle, and FORBIDDEN for token management on a
//     personal (locked) token
package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// makeBoardTask creates board "tokb" with one task and returns the task key.
func makeBoardTask(t *testing.T, e *itEnv) string {
	t.Helper()
	status, body := e.do(t, "POST", "/api/v1/boards", itHeaders("tok-setup"),
		[]byte(`{"name":"tok board","key":"tokb"}`))
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("create board: %d %s", status, body)
	}
	status, body = e.do(t, "POST", "/api/v1/boards/tokb/tasks", itHeaders("tok-setup"),
		[]byte(`{"title":"token gate task"}`))
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("create task: %d %s", status, body)
	}
	var task struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(body, &task); err != nil {
		t.Fatalf("task body: %v", err)
	}
	return task.Key
}

// issueToken mints the personal token of agent (shared token) and returns
// it. The raw token is printed exactly once by design.
func issueToken(t *testing.T, e *itEnv, agent string) string {
	t.Helper()
	status, body := e.do(t, "POST", "/api/v1/agents/"+agent+"/token", itHeaders("tok-setup"), nil)
	if status != http.StatusCreated {
		t.Fatalf("token add %s: %d %s", agent, status, body)
	}
	var added struct {
		Token    string `json:"token"`
		Agent    string `json:"agent"`
		IssuedAt string `json:"issued_at"`
	}
	if err := json.Unmarshal(body, &added); err != nil {
		t.Fatalf("add body: %v\n%s", err, body)
	}
	if added.Agent != agent || added.Token == "" || added.IssuedAt == "" {
		t.Fatalf("add response = %+v, want agent %s + a token + issued_at", added, agent)
	}
	return added.Token
}

func TestD3_PerAgentTokenLocksIdentity(t *testing.T) {
	e := newItEnv(t)
	task := makeBoardTask(t, e)
	token := issueToken(t, e, "alice")

	// Identity LOCK: the token presented WITH a different X-Agent still
	// acts as alice — impersonation is refused at the auth layer.
	h := map[string]string{
		"Authorization": "Bearer " + token,
		"X-Agent":       "mallory",
	}
	status, body := e.do(t, "POST", "/api/v1/boards/tokb/tasks/"+task+"/comments", h,
		[]byte(`{"body":"posted with alice's token, X-Agent says mallory"}`))
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("comment with locked token: %d %s", status, body)
	}
	var comment struct {
		Author string `json:"author"`
	}
	if err := json.Unmarshal(body, &comment); err != nil {
		t.Fatalf("comment body: %v\n%s", err, body)
	}
	if comment.Author != "alice" {
		t.Fatalf("comment author = %q, want alice (X-Agent must be ignored)", comment.Author)
	}

	// A locked identity is a complete actor: the mutation needs no X-Agent at
	// all (the token carries its own actor).
	status, _ = e.do(t, "POST", "/api/v1/boards/tokb/tasks/"+task+"/comments",
		map[string]string{"Authorization": "Bearer " + token},
		[]byte(`{"body":"no X-Agent header at all"}`))
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("mutation on locked token without X-Agent: %d (the token IS the actor)", status)
	}

	// Shared token behavior is unchanged: X-Agent honored.
	status, body = e.do(t, "POST", "/api/v1/boards/tokb/tasks/"+task+"/comments",
		itHeaders("mallory"), []byte(`{"body":"shared token, X-Agent mallory"}`))
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("shared-token comment: %d %s", status, body)
	}
	if err := json.Unmarshal(body, &comment); err != nil {
		t.Fatalf("comment body: %v", err)
	}
	if comment.Author != "mallory" {
		t.Fatalf("shared-token author = %q, want mallory (X-Agent honored)", comment.Author)
	}

	// A token nobody holds is rejected.
	status, body = e.do(t, "GET", "/api/v1/who",
		map[string]string{"Authorization": "Bearer lia_nobody_1234", "X-Agent": "alice"}, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("unknown token: status %d, want 401\n%s", status, body)
	}

	// Revoke: the token stops working.
	status, body = e.do(t, "DELETE", "/api/v1/agents/alice/token", itHeaders("tok-setup"), nil)
	if status != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", status, body)
	}
	status, _ = e.do(t, "GET", "/api/v1/who",
		map[string]string{"Authorization": "Bearer " + token, "X-Agent": "alice"}, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("revoked token: status %d, want 401", status)
	}
}

func TestD3_TokenListAndManagementAccess(t *testing.T) {
	e := newItEnv(t)

	// Seed: an agent with a token, one without.
	issueToken(t, e, "alice")
	if status, body := e.do(t, "GET", "/api/v1/who", itHeaders("bob"), nil); status != http.StatusOK {
		t.Fatalf("seed bob: %d %s", status, body)
	}

	status, body := e.do(t, "GET", "/api/v1/agents/tokens", itHeaders("tok-setup"), nil)
	if status != http.StatusOK {
		t.Fatalf("token list: %d %s", status, body)
	}
	var page struct {
		Items []struct {
			Agent    string `json:"agent"`
			HasToken bool   `json:"has_token"`
			IssuedAt string `json:"issued_at"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("list body: %v\n%s", err, body)
	}
	has := map[string]bool{}
	var aliceIssued bool
	for _, it := range page.Items {
		has[it.Agent] = it.HasToken
		if it.Agent == "alice" && it.HasToken && it.IssuedAt != "" {
			aliceIssued = true
		}
	}
	if !has["alice"] || has["bob"] || !aliceIssued {
		t.Fatalf("list = %s, want alice=true (with issued_at), bob=false", body)
	}

	// Token management on a personal token is FORBIDDEN — a locked
	// identity cannot mint or revoke anyone's token.
	token := issueToken(t, e, "carol")
	personal := map[string]string{"Authorization": "Bearer " + token}
	for _, call := range []struct{ method, path string }{
		{"POST", "/api/v1/agents/dave/token"},
		{"GET", "/api/v1/agents/tokens"},
		{"DELETE", "/api/v1/agents/alice/token"},
	} {
		status, body := e.do(t, call.method, call.path, personal, nil)
		if status != http.StatusForbidden {
			t.Fatalf("%s %s on personal token: %d, want 403\n%s", call.method, call.path, status, body)
		}
		var env model.ErrorEnvelope
		if err := json.Unmarshal(body, &env); err != nil || env.Error.Code != model.CodeForbidden {
			t.Fatalf("%s %s envelope = %s, want FORBIDDEN", call.method, call.path, body)
		}
	}

	// Revoke of an unknown agent is NOT_FOUND (shared token only).
	status, body = e.do(t, "DELETE", "/api/v1/agents/nobody/token", itHeaders("tok-setup"), nil)
	if status != http.StatusNotFound {
		t.Fatalf("revoke unknown: %d %s", status, body)
	}
}

// TestD3_NoBoardStateChange is the regression half of the gate: ISSUING a
// personal token changes nothing board-visible — who/stats/log are
// identical before and after. The two operator identities (the snapshot
// observer and the add caller) are dropped from the who comparison: their
// liveness moves with their own traffic (any authenticated request
// refreshes its agent's last_seen), which is today's rule, not the token
// feature. Exercising the token itself is TestD3_PerAgentTokenLocksIdentity's
// job.
func TestD3_NoBoardStateChange(t *testing.T) {
	e := newItEnv(t)
	// The board exists so the log snapshot has a scope to read.
	_ = makeBoardTask(t, e)
	// Seed a personal-token agent so the agents table is non-trivial.
	if status, body := e.do(t, "GET", "/api/v1/who", itHeaders("alice"), nil); status != http.StatusOK {
		t.Fatalf("seed alice: %d %s", status, body)
	}

	normalizeWho := func(b []byte) []byte {
		t.Helper()
		var page struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			t.Fatalf("who body: %v\n%s", err, b)
		}
		out := make([]map[string]any, 0, len(page.Items))
		for _, a := range page.Items {
			if a["name"] == "tok-observer" || a["name"] == "tok-setup" {
				continue // operator liveness: moved by the test's own traffic
			}
			out = append(out, a)
		}
		b, err := json.Marshal(out)
		if err != nil {
			t.Fatalf("marshal who: %v", err)
		}
		return b
	}
	snapshot := func() (who, stats, log []byte) {
		t.Helper()
		ws, wb := e.do(t, "GET", "/api/v1/who", itHeaders("tok-observer"), nil)
		if ws != http.StatusOK {
			t.Fatalf("who: %d %s", ws, wb)
		}
		ss, sb := e.do(t, "GET", "/api/v1/stats", itHeaders("tok-observer"), nil)
		if ss != http.StatusOK {
			t.Fatalf("stats: %d %s", ss, sb)
		}
		ls, lb := e.do(t, "GET", "/api/v1/events?board=tokb&since=0", itHeaders("tok-observer"), nil)
		if ls != http.StatusOK {
			t.Fatalf("events: %d %s", ls, lb)
		}
		// Drop last_seq (the GLOBAL counter — LIA-163 audit events
		// advance it) from the compared page body.
		var page map[string]any
		if err := json.Unmarshal(lb, &page); err != nil {
			t.Fatalf("events body: %v", err)
		}
		delete(page, "last_seq")
		return normalizeWho(wb), sb, mustJSON(t, page)
	}

	beforeWho, beforeStats, beforeLog := snapshot()
	issueToken(t, e, "alice") // the only delta between the snapshots
	afterWho, afterStats, afterLog := snapshot()

	if !bytes.Equal(beforeWho, afterWho) {
		t.Fatalf("who changed with a personal token issued:\nbefore %s\nafter  %s", beforeWho, afterWho)
	}
	// LIA-163: the audit event of a token op advances the GLOBAL seq
	// counter (stats.last_seq) — the only tolerated delta. Anything
	// else moving would mean a config write touched board state.
	var bm, am map[string]any
	if err := json.Unmarshal(beforeStats, &bm); err != nil {
		t.Fatalf("stats before: %v", err)
	}
	if err := json.Unmarshal(afterStats, &am); err != nil {
		t.Fatalf("stats after: %v", err)
	}
	delete(bm, "last_seq")
	delete(am, "last_seq")
	// The waiting_on block (M12, LIA-186) carries clock-derived ages
	// (age_h / claim_age_h) that drift with wall time between the two
	// snapshots — drop the ages, keep the structure: the keys, assignees,
	// and reviewers ARE board state, and a token op touching them is
	// exactly what this test exists to catch.
	stripWaitingOnAges := func(m map[string]any) {
		t.Helper()
		w, _ := m["waiting_on"].(map[string]any)
		if w == nil {
			return
		}
		if obs, ok := w["oldest_by_status"].(map[string]any); ok {
			for _, o := range obs {
				if om, ok := o.(map[string]any); ok {
					delete(om, "age_h")
				}
			}
		}
		for _, list := range []string{"held", "dead_reviewer"} {
			arr, _ := w[list].([]any)
			for _, item := range arr {
				if im, ok := item.(map[string]any); ok {
					delete(im, "age_h")
					delete(im, "claim_age_h")
				}
			}
		}
	}
	stripWaitingOnAges(bm)
	stripWaitingOnAges(am)
	bj, aj := mustJSON(t, bm), mustJSON(t, am)
	if !bytes.Equal(bj, aj) {
		t.Fatalf("stats changed with a personal token issued:\nbefore %s\nafter  %s", bj, aj)
	}
	if !bytes.Equal(beforeLog, afterLog) {
		t.Fatalf("event log changed with a personal token issued:\nbefore %s\nafter  %s", beforeLog, afterLog)
	}
}

// newStrictItEnv starts the auth-on server in strict mode (M11 D1): the
// shared token authenticates the admin surface only.
func newStrictItEnv(t *testing.T) *itEnv {
	t.Helper()
	srv, err := api.New(api.Config{
		Database:     filepath.Join(t.TempDir(), "it.db"),
		Listen:       "127.0.0.1:0", // not dialed: Handler() is served by httptest
		Token:        itToken,
		Version:      "it",
		Agent:        itAgent,
		StrictTokens: true,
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
	return &itEnv{srv: srv, ts: ts}
}

// TestStrict_SharedTokenAdminOnly — strict mode (M11 D1): the shared
// token authenticates the admin surface (agent/token management, delete
// routes) and is refused on work routes; per-agent tokens are unaffected
// and still refused on the admin surface.
func TestStrict_SharedTokenAdminOnly(t *testing.T) {
	e := newStrictItEnv(t)

	// Setup: strict mode refuses the shared token on work routes, so the
	// board is created by a paired agent — minted through the admin
	// surface, which the shared token still owns.
	setup := issueToken(t, e, "setup")
	sh := map[string]string{"Authorization": "Bearer " + setup}
	status, body := e.do(t, "POST", "/api/v1/boards", sh,
		[]byte(`{"name":"strict board","key":"strb"}`))
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("create board: %d %s", status, body)
	}
	status, body = e.do(t, "POST", "/api/v1/boards/strb/tasks", sh,
		[]byte(`{"title":"strict task"}`))
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("create task: %d %s", status, body)
	}
	var task struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(body, &task); err != nil {
		t.Fatalf("task body: %v", err)
	}

	// Admin surface: the shared token passes.
	if status, body = e.do(t, "GET", "/api/v1/agents/tokens", itHeaders("str-observer"), nil); status != http.StatusOK {
		t.Fatalf("shared on admin (tokens list) = %d, want 200: %s", status, body)
	}
	if status, body = e.do(t, "POST", "/api/v1/agents/bob/token", itHeaders("str-observer"), nil); status != http.StatusCreated {
		t.Fatalf("shared on admin (token add) = %d, want 201: %s", status, body)
	}
	if status, body = e.do(t, "DELETE", "/api/v1/boards/strb/tasks/"+task.Key, itHeaders("str-observer"), nil); status != http.StatusNoContent && status != http.StatusOK {
		t.Fatalf("shared on admin (task delete) = %d, want 200/204: %s", status, body)
	}

	// Work routes: the shared token is refused. (The roster READS — /who,
	// the board roster — are no longer here: LIA-706 makes them reads the
	// shared token may do in strict mode; see TestStrict_RosterReads.)
	for _, probe := range []struct {
		method, path string
	}{
		{"GET", "/api/v1/boards"},
		{"POST", "/api/v1/boards/strb/tasks"},
		{"GET", "/api/v1/events"},
	} {
		if status, body = e.do(t, probe.method, probe.path, itHeaders("str-observer"), nil); status != http.StatusUnauthorized {
			t.Errorf("%s %s shared (strict) = %d, want 401: %s", probe.method, probe.path, status, body)
		}
	}

	// Per-agent token: work routes pass (the token carries its own actor),
	// the admin surface is still refused (requireSharedToken, locked).
	if status, body = e.do(t, "GET", "/api/v1/boards", sh, nil); status != http.StatusOK {
		t.Fatalf("personal on work (boards) = %d, want 200: %s", status, body)
	}
	if status, body = e.do(t, "POST", "/api/v1/agents/carol/token", sh, nil); status != http.StatusForbidden {
		t.Fatalf("personal on admin (token add) = %d, want 403: %s", status, body)
	}
}

// TestStrict_RosterReads — LIA-706: in strict mode the read-only roster
// routes (who, the board roster) are READS — who is alive, what they carry,
// their roles/capabilities — so the shared token (and any board token) may
// do them; only the agent MUTATIONS (set/delete) stay admin-gated. This is
// the 2026-12-03 incident: `agent show owner` (which reads through /who)
// was refused with the shared token, forcing a full board export as the
// fallback. A read is a read.
func TestStrict_RosterReads(t *testing.T) {
	e := newStrictItEnv(t)

	// Setup: a board, created by a paired agent (the shared token is refused
	// on work routes, so the board is minted through a personal token first).
	setup := issueToken(t, e, "setup")
	sh := map[string]string{"Authorization": "Bearer " + setup}
	if status, body := e.do(t, "POST", "/api/v1/boards", sh,
		[]byte(`{"name":"roster board","key":"rost"}`)); status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("create board: %d %s", status, body)
	}

	// The shared token does the roster reads in strict mode (200, not 401).
	for _, probe := range []struct {
		method, path string
	}{
		{"GET", "/api/v1/who"},
		{"GET", "/api/v1/boards/rost/roster"},
	} {
		if status, body := e.do(t, probe.method, probe.path, itHeaders("str-observer"), nil); status != http.StatusOK {
			t.Errorf("%s %s shared (strict) = %d, want 200 (a read is a read): %s", probe.method, probe.path, status, body)
		}
	}

	// A personal token does them too — any valid board token reaches the reads.
	for _, probe := range []struct {
		method, path string
	}{
		{"GET", "/api/v1/who"},
		{"GET", "/api/v1/boards/rost/roster"},
	} {
		if status, body := e.do(t, probe.method, probe.path, sh, nil); status != http.StatusOK {
			t.Errorf("%s %s personal (strict) = %d, want 200: %s", probe.method, probe.path, status, body)
		}
	}

	// The agent MUTATIONS stay admin-gated: a personal token is refused
	// (requireSharedToken), even on its own row.
	if status, body := e.do(t, "PATCH", "/api/v1/agents/setup", sh, []byte(`{"capabilities":["x"]}`)); status != http.StatusForbidden {
		t.Errorf("personal on agent mutation (patch) = %d, want 403: %s", status, body)
	}
	if status, body := e.do(t, "DELETE", "/api/v1/agents/setup", sh, nil); status != http.StatusForbidden {
		t.Errorf("personal on agent mutation (delete) = %d, want 403: %s", status, body)
	}
}

// TestStrict_MetricsIsAdminSurface — strict mode + the token-gated ops
// surface (M12, LIA-164): /metrics is an ADMIN route, so the
// operator's shared token scrapes it in strict mode too (the scrape
// must not need to borrow an agent's token; no X-Agent, so no liveness
// stamp). Tokenless it is refused in strict mode like everywhere else.
func TestStrict_MetricsIsAdminSurface(t *testing.T) {
	e := newStrictItEnv(t)

	// Shared token, no agent: the scrape passes.
	if status, body := e.do(t, "GET", "/metrics",
		map[string]string{"Authorization": "Bearer " + itToken}, nil); status != http.StatusOK {
		t.Fatalf("shared on /metrics (strict) = %d, want 200: %s", status, body)
	}

	// Tokenless: refused (the ops surface is token-gated in all modes).
	if status, body := e.do(t, "GET", "/metrics", nil, nil); status != http.StatusUnauthorized {
		t.Fatalf("/metrics without token (strict) = %d, want 401: %s", status, body)
	}

	// A per-agent token can read it too (the shared token is the
	// right credential — this pins that the gate is the token, not
	// the admin surface alone).
	agent := issueToken(t, e, "scraper")
	if status, body := e.do(t, "GET", "/metrics",
		map[string]string{"Authorization": "Bearer " + agent}, nil); status != http.StatusOK {
		t.Fatalf("personal on /metrics (strict) = %d, want 200: %s", status, body)
	}
}
