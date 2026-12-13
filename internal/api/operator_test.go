// SPDX-License-Identifier: AGPL-3.0-only

// operator_test.go — LIA-282 wire pins: the operator (human) token kind
// over real HTTP:
//
//   - mint: ?kind=operator returns the principal class in the response and
//     the token list; an unknown kind is a 400
//   - identity LOCK: an operator token acts as that operator with X-Agent
//     ignored — the audit trail carries the operator's name, and the
//     forced move's event carries the operator's name
//   - work routes: an operator token is a complete actor (the shared
//     token's strict mode is unchanged: shared = admin only, 401 on work)
//   - admin surface (LIA-400): the operator kind joins the shared token
//     on the token + account routes (TestOperatorTokenAdminSurface); a
//     locked agent- or account-kind token is still refused 403
//   - gate field: a locked operator token joins the operator class
//     (the workflow gate field is settable where the agent class is 403)
package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// issueTokenKind mints a principal-kind token for agent through the admin
// surface (shared token) and returns the raw token.
func issueTokenKind(t *testing.T, e *itEnv, agent, kind string) string {
	t.Helper()
	status, body := e.do(t, "POST", "/api/v1/agents/"+agent+"/token?kind="+kind, itHeaders("tok-setup"), nil)
	if status != http.StatusCreated {
		t.Fatalf("token add %s (kind %s): %d %s", agent, kind, status, body)
	}
	var added model.TokenResult
	if err := json.Unmarshal(body, &added); err != nil {
		t.Fatalf("add body: %v\n%s", err, body)
	}
	if added.Agent != agent || added.Token == "" || added.Kind != kind {
		t.Fatalf("add response = %+v, want agent %s + token + kind %s", added, agent, kind)
	}
	return added.Token
}

func TestOperatorTokenMintLockAndWork(t *testing.T) {
	e := newItEnv(t)

	// Mint: the response carries the principal class.
	token := issueTokenKind(t, e, "boss", "operator")

	// The token list carries the kind.
	st, data := e.do(t, "GET", "/api/v1/agents/tokens", itHeaders("tok-setup"), nil)
	var tl struct {
		Items []model.TokenInfo `json:"items"`
	}
	if st != http.StatusOK || json.Unmarshal(data, &tl) != nil {
		t.Fatalf("token list: %d %s", st, data)
	}
	var boss *model.TokenInfo
	for i := range tl.Items {
		if tl.Items[i].Agent == "boss" {
			boss = &tl.Items[i]
		}
	}
	if boss == nil || boss.Kind != "operator" || !boss.HasToken {
		t.Fatalf("token list must show boss/operator with a token: %+v", tl.Items)
	}

	// An unknown kind is a 400 (the store validates the value).
	st, data = e.do(t, "POST", "/api/v1/agents/nobody/token?kind=guru", itHeaders("tok-setup"), nil)
	wantEnv(t, st, data, http.StatusBadRequest, model.CodeBadRequest)

	// Admin surface (LIA-400): the operator kind joins the shared token
	// on the token routes — minting another agent's token is its job.
	// (TestOperatorTokenAdminSurface pins the full surface.)
	oh := map[string]string{"Authorization": "Bearer " + token}
	st, data = e.do(t, "POST", "/api/v1/agents/other/token", oh, nil)
	if st != http.StatusCreated {
		t.Fatalf("operator mint on the admin surface: %d %s", st, data)
	}

	// Identity LOCK on a work route: the operator token moves a row
	// assigned to someone else, with X-Agent ignored — the audit trail
	// carries the operator's name (the forced mark in the event data).
	task := makeBoardTask(t, e)
	st, data = e.do(t, "PATCH", "/api/v1/boards/tokb/tasks/"+task, itHeaders("tok-setup"),
		[]byte(`{"status":"ready","version":1}`))
	if st != http.StatusOK {
		t.Fatalf("move to ready: %d %s", st, data)
	}
	st, data = e.do(t, "PATCH", "/api/v1/boards/tokb/tasks/"+task,
		map[string]string{"Authorization": "Bearer " + token, "X-Agent": "alice"},
		[]byte(`{"status":"done","note":"owner closed it","version":2}`))
	if st != http.StatusOK {
		t.Fatalf("operator forced move: %d %s", st, data)
	}
	st, data = e.do(t, "GET", "/api/v1/events?board=tokb", itHeaders("tok-setup"), nil)
	var ep model.EventsPage
	if st != http.StatusOK || json.Unmarshal(data, &ep) != nil {
		t.Fatalf("events: %d %s", st, data)
	}
	// The move events: the last is the operator's (the ready move was
	// the setup actor's).
	var last *model.Event
	for i := range ep.Items {
		if ep.Items[i].Kind == model.EventTaskMoved {
			last = &ep.Items[i]
		}
	}
	if last == nil || last.Actor != "boss" {
		t.Fatalf("the forced move's event must carry the operator's name: %+v", last)
	}
	if d, ok := last.Data.(map[string]any); !ok || d["forced"] != true {
		t.Fatalf("the forced move's event must carry the forced mark: %+v", last.Data)
	}
}

// TestOperatorTokenClient — the REST client's token surface (LIA-282,
// LIA-531): the kindless mint ("") rides the bare path — the server
// preserves an existing row's kind, a new row defaults to agent; an
// EXPLICIT kind, including agent, rides the ?kind= parameter and sets
// the row's class. The response carries the kind the row holds.
func TestOperatorTokenClient(t *testing.T) {
	e := newItEnv(t)
	remote := api.NewRemote(e.ts.URL, itToken, "tok-setup")
	ctx := context.Background()

	res, err := remote.AddAgentToken(ctx, "cboss", string(model.AgentKindOperator), "")
	if err != nil {
		t.Fatalf("client add (operator): %v", err)
	}
	if res.Agent != "cboss" || res.Kind != string(model.AgentKindOperator) || res.Token == "" {
		t.Fatalf("client add (operator) result = %+v", res)
	}
	res, err = remote.AddAgentToken(ctx, "cworker", "", "")
	if err != nil {
		t.Fatalf("client add (default): %v", err)
	}
	if res.Kind != string(model.AgentKindAgent) {
		t.Fatalf("client add (default) kind = %q, want %q", res.Kind, model.AgentKindAgent)
	}
	// Explicit agent on an operator row: the demotion rides the wire
	// and lands (LIA-531).
	res, err = remote.AddAgentToken(ctx, "cboss", string(model.AgentKindAgent), "")
	if err != nil {
		t.Fatalf("client add (explicit agent): %v", err)
	}
	if res.Kind != string(model.AgentKindAgent) {
		t.Fatalf("explicit agent kind = %q, want agent (the row's class after the explicit demotion)", res.Kind)
	}
}

func TestOperatorTokenStrictMode(t *testing.T) {
	e := newStrictItEnv(t)

	// Strict mode is unchanged: the shared token is refused on work routes.
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders("strict-op"),
		[]byte(`{"name":"strict op board","key":"soqb"}`))
	wantEnv(t, st, data, http.StatusUnauthorized, model.CodeAuthRequired)

	// The operator token is a per-agent token: the full work surface,
	// including in strict mode (minted through the admin surface, which
	// the shared token still owns).
	token := issueTokenKind(t, e, "boss", "operator")
	oh := map[string]string{"Authorization": "Bearer " + token}
	st, data = e.do(t, "POST", "/api/v1/boards", oh,
		[]byte(`{"name":"strict op board","key":"soqb"}`))
	if st != http.StatusCreated {
		t.Fatalf("operator token must work on work routes in strict mode: %d %s", st, data)
	}
}

func TestOperatorTokenGateField(t *testing.T) {
	e := newItEnv(t)
	const bk = "gatedop"
	makeGateBoard(t, e, bk)

	// The agent class is refused (the existing law, unchanged).
	agentTok := issueToken(t, e, "worker")
	agentHdr := map[string]string{"Authorization": "Bearer " + agentTok, "X-Agent": "worker"}
	status, data := putWorkflow(t, e, bk, gatedW1("/opt/checks/gate.sh"), agentHdr)
	wantEnv(t, status, data, http.StatusForbidden, model.CodeForbidden)

	// A locked operator token joins the operator class: the gate field is
	// settable (no X-Agent needed — the token carries its own actor).
	opTok := issueTokenKind(t, e, "boss", "operator")
	status, data = putWorkflow(t, e, bk, gatedW1("/opt/checks/gate.sh"),
		map[string]string{"Authorization": "Bearer " + opTok})
	if status != http.StatusOK {
		t.Fatalf("operator-class gate field: %d %s", status, data)
	}
	var got model.Board
	if st, db := e.do(t, "GET", "/api/v1/boards/"+bk, itHeaders("tok-setup"), nil); st != http.StatusOK {
		t.Fatalf("board read: %d %s", st, db)
	} else if err := json.Unmarshal(db, &got); err != nil {
		t.Fatalf("board body: %v", err)
	}
	if st, _ := got.Workflow.Status("done"); st.Gate == nil {
		t.Fatalf("operator-class gate field must be set: %+v", got.Workflow)
	}
}

// TestOperatorTokenAdminSurface pins LIA-400: the operator kind joins
// the shared token on the token + account admin routes (mode A) — the
// human authority manages credentials — and the audit trail carries
// the operator's name. A locked agent- or account-kind token is still
// refused 403 on both route families, and a mode B owned board's agent
// tokens stay owner-only (the operator token is refused there — the
// mode B branch is untouched).
func TestOperatorTokenAdminSurface(t *testing.T) {
	e := newItEnv(t)
	opTok := issueTokenKind(t, e, "boss", string(model.AgentKindOperator))
	oh := map[string]string{"Authorization": "Bearer " + opTok}

	// Issue: the operator mints an agent token; the audit trail (the
	// global log) carries the operator's name, not the shared actor.
	st, data := e.do(t, "POST", "/api/v1/agents/worker/token", oh, nil)
	var issued model.TokenResult
	if st != http.StatusCreated || json.Unmarshal(data, &issued) != nil ||
		issued.Token == "" || issued.Kind != string(model.AgentKindAgent) {
		t.Fatalf("operator issue: %d %s", st, data)
	}
	if ev := auditEvents(t, e)[string(model.EventTokenIssued)]; ev.Actor != "boss" {
		t.Fatalf("the token-issued audit actor = %q, want boss (the operator's name)", ev.Actor)
	}

	// List: the operator reads the token inventory.
	st, data = e.do(t, "GET", "/api/v1/agents/tokens", oh, nil)
	var tl struct {
		Items []model.TokenInfo `json:"items"`
	}
	if st != http.StatusOK || json.Unmarshal(data, &tl) != nil {
		t.Fatalf("operator token list: %d %s", st, data)
	}
	var worker *model.TokenInfo
	for i := range tl.Items {
		if tl.Items[i].Agent == "worker" {
			worker = &tl.Items[i]
		}
	}
	if worker == nil || !worker.HasToken {
		t.Fatalf("token list = %+v, want worker with a token", tl.Items)
	}

	// Revoke: the operator revokes the token it minted; the token stops
	// authenticating.
	st, data = e.do(t, "DELETE", "/api/v1/agents/worker/token", oh, nil)
	if st != http.StatusNoContent {
		t.Fatalf("operator revoke: %d %s", st, data)
	}
	st, _ = e.do(t, "GET", "/api/v1/who",
		map[string]string{"Authorization": "Bearer " + issued.Token}, nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("revoked operator-minted token still authenticates: %d, want 401", st)
	}

	// Account routes: create / list / revoke-token / delete, all on the
	// operator token.
	st, data = e.do(t, "POST", "/api/v1/accounts", oh, []byte(`{"name":"alice"}`))
	var acct model.AccountResult
	if st != http.StatusCreated || json.Unmarshal(data, &acct) != nil || acct.Token == "" {
		t.Fatalf("operator account create: %d %s", st, data)
	}
	st, data = e.do(t, "GET", "/api/v1/accounts", oh, nil)
	var accts struct {
		Items []model.Account `json:"items"`
	}
	if st != http.StatusOK || json.Unmarshal(data, &accts) != nil {
		t.Fatalf("operator account list: %d %s", st, data)
	}
	var alice *model.Account
	for i := range accts.Items {
		if accts.Items[i].Name == "alice" {
			alice = &accts.Items[i]
		}
	}
	if alice == nil || !alice.HasToken {
		t.Fatalf("account list = %+v, want alice with a token", accts.Items)
	}
	st, data = e.do(t, "DELETE", "/api/v1/accounts/alice/token", oh, nil)
	if st != http.StatusNoContent {
		t.Fatalf("operator account-token revoke: %d %s", st, data)
	}
	st, data = e.do(t, "DELETE", "/api/v1/accounts/alice", oh, nil)
	if st != http.StatusNoContent {
		t.Fatalf("operator account delete: %d %s", st, data)
	}
	st, data = e.do(t, "DELETE", "/api/v1/accounts/nobody", oh, nil)
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)

	// A locked agent-kind token is still refused on both route families
	// (the token-route half is TestD3_TokenListAndManagementAccess's pin).
	agTok := issueToken(t, e, "carol")
	agH := map[string]string{"Authorization": "Bearer " + agTok}
	st, data = e.do(t, "POST", "/api/v1/agents/dave/token", agH, nil)
	wantEnv(t, st, data, http.StatusForbidden, model.CodeForbidden)
	st, data = e.do(t, "POST", "/api/v1/accounts", agH, []byte(`{"name":"eve"}`))
	wantEnv(t, st, data, http.StatusForbidden, model.CodeForbidden)

	// A locked account-kind token is still refused on both families (the
	// mode B principal manages its boards' agent tokens — never the
	// global admin surface).
	st, data = e.do(t, "POST", "/api/v1/accounts", itHeaders("tok-setup"),
		[]byte(`{"name":"owner1"}`))
	var owner model.AccountResult
	if st != http.StatusCreated || json.Unmarshal(data, &owner) != nil || owner.Token == "" {
		t.Fatalf("shared account create: %d %s", st, data)
	}
	acH := map[string]string{"Authorization": "Bearer " + owner.Token}
	st, data = e.do(t, "POST", "/api/v1/agents/zed/token", acH, nil)
	wantEnv(t, st, data, http.StatusForbidden, model.CodeForbidden)
	st, data = e.do(t, "GET", "/api/v1/accounts", acH, nil)
	wantEnv(t, st, data, http.StatusForbidden, model.CodeForbidden)

	// Mode B is untouched: an owned board's agent tokens are the owner
	// account's alone — the operator token is refused there.
	st, data = e.do(t, "POST", "/api/v1/boards", mbHeaders(owner.Token, ""),
		[]byte(`{"key":"ownedb"}`))
	if st != http.StatusCreated {
		t.Fatalf("owner creates board: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/agents/w1/token?board=ownedb", oh, nil)
	wantEnv(t, st, data, http.StatusForbidden, model.CodeForbidden)
}
