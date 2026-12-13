// SPDX-License-Identifier: AGPL-3.0-only

// sessions_test.go — LIA-401 wire fixtures: server-side sessions (the
// one-time-token-entry credential) over real HTTP, on a fresh database:
//
//   - login with each token class yields a session that behaves as that
//     class (the agent kind is refused from the admin surface, the
//     operator kind is granted the gate field, the account kind rides
//     the board-owner scope, the shared kind is the shared class —
//     admin-only in strict mode — with the X-Agent frozen at login)
//   - an expired session is refused (401 class) and pruned on sight
//   - revocation kills the session immediately (the next request 401s)
//   - a shared-kind login stores subject shared
//   - listing visibility: the operator and shared classes see all
//     sessions, a locked caller sees its own subject's only
//   - the id is shown once (the create response); listings carry the
//     prefix, never the credential
package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// exchange calls POST /api/v1/sessions with the given bearer (and the
// optional X-Agent header) and returns the created session (the full id,
// shown once).
func exchange(t *testing.T, e *itEnv, bearer, xAgent string) model.Session {
	t.Helper()
	h := map[string]string{"Authorization": "Bearer " + bearer}
	if xAgent != "" {
		h["X-Agent"] = xAgent
	}
	st, d := e.do(t, "POST", "/api/v1/sessions", h, nil)
	if st != http.StatusCreated {
		t.Fatalf("exchange %s: %d %s", bearer[:min(8, len(bearer))]+"…", st, d)
	}
	var s model.Session
	if err := json.Unmarshal(d, &s); err != nil {
		t.Fatalf("exchange body: %v\n%s", err, d)
	}
	return s
}

// listSessionViews returns GET /api/v1/sessions for the given headers.
func listSessionViews(t *testing.T, e *itEnv, headers map[string]string) ([]model.SessionView, int) {
	t.Helper()
	st, d := e.do(t, "GET", "/api/v1/sessions", headers, nil)
	var page model.SessionPage
	if err := json.Unmarshal(d, &page); err != nil {
		t.Fatalf("list sessions: %d %v\n%s", st, err, d)
	}
	return page.Items, st
}

// meWith returns the /me identity for a credential bearer.
func meWith(t *testing.T, e *itEnv, bearer string) (string, string) {
	t.Helper()
	st, d := e.do(t, "GET", "/api/v1/me", map[string]string{"Authorization": "Bearer " + bearer}, nil)
	if st != http.StatusOK {
		t.Fatalf("me with %s: %d %s", bearer[:min(8, len(bearer))]+"…", st, d)
	}
	var m struct {
		Agent string `json:"agent"`
		Kind  string `json:"kind"`
	}
	if err := json.Unmarshal(d, &m); err != nil {
		t.Fatalf("me body: %v\n%s", err, d)
	}
	return m.Agent, m.Kind
}

// TestSessionAgentKind — a session minted from an agent-kind (worker
// default) token behaves exactly as that token: the identity is locked,
// work routes are open, the admin surface is refused (403), and the
// listing shows only this subject's sessions.
func TestSessionAgentKind(t *testing.T) {
	e := newItEnv(t)

	tok := issueToken(t, e, "worker")
	sess := exchange(t, e, tok, "")
	if sess.Subject != "worker" || sess.Kind != "agent" {
		t.Fatalf("agent-kind login = %q/%q, want worker/agent", sess.Subject, sess.Kind)
	}
	if !strings.HasPrefix(sess.ID, "sess_") || len(sess.ID) != len("sess_")+32 {
		t.Fatalf("session id shape: %q", sess.ID)
	}

	// The identity is locked on the session, like on the token.
	agent, kind := meWith(t, e, sess.ID)
	if agent != "worker" || kind != "agent" {
		t.Fatalf("me with session = %q/%q, want worker/agent", agent, kind)
	}

	// Work route: the session moves a row (the token's power, unchanged).
	task := makeBoardTask(t, e)
	st, d := e.do(t, "PATCH", "/api/v1/boards/tokb/tasks/"+task,
		map[string]string{"Authorization": "Bearer " + sess.ID, "X-Agent": "impostor"},
		[]byte(`{"status":"ready","version":1}`))
	if st != http.StatusOK {
		t.Fatalf("work route with the session (X-Agent ignored): %d %s", st, d)
	}

	// Admin surface: a locked session is refused from token management,
	// exactly like the token.
	st, d = e.do(t, "POST", "/api/v1/agents/other/token",
		map[string]string{"Authorization": "Bearer " + sess.ID}, nil)
	wantEnv(t, st, d, http.StatusForbidden, model.CodeForbidden)

	// The listing shows only this subject's sessions (the shared class
	// sees them all; the agent kind sees its own).
	views, st := listSessionViews(t, e, map[string]string{"Authorization": "Bearer " + sess.ID})
	if st != http.StatusOK || len(views) != 1 {
		t.Fatalf("agent-kind listing = %d items (status %d), want 1", len(views), st)
	}
	if views[0].Subject != "worker" {
		t.Fatalf("agent-kind listing item = %q, want worker", views[0].Subject)
	}
}

// TestSessionOperatorKind — a session minted from an operator token
// behaves exactly as that token: the identity is locked, the gate
// field is granted (the operator class on the wire), and the token
// routes ride the operator kind (LIA-400: requireAdminToken — the
// shared token or the locked operator kind).
func TestSessionOperatorKind(t *testing.T) {
	e := newItEnv(t)

	tok := issueTokenKind(t, e, "boss", "operator")
	sess := exchange(t, e, tok, "")
	if sess.Subject != "boss" || sess.Kind != "operator" {
		t.Fatalf("operator-kind login = %q/%q, want boss/operator", sess.Subject, sess.Kind)
	}

	// Gate field (Status.Gate, the caller-class law): the operator
	// session joins the operator class, like the token.
	const bk = "sesgate"
	makeGateBoard(t, e, bk)
	st, d := putWorkflow(t, e, bk, gatedW1("/bin/true"),
		map[string]string{"Authorization": "Bearer " + sess.ID})
	if st != http.StatusOK {
		t.Fatalf("gate field with the operator session: %d %s", st, d)
	}
	got := readItBoard(t, e, bk, map[string]string{"Authorization": "Bearer " + sess.ID})
	if gs, _ := got.Workflow.Status("done"); gs.Gate == nil || gs.Gate.Cmd != "/bin/true" {
		t.Fatalf("gate field did not land: %+v", gs)
	}

	// An agent-kind session is refused on the same gate edit (the
	// caller-class law: the agent class cannot set the gate field).
	agentTok := issueToken(t, e, "worker")
	agentSess := exchange(t, e, agentTok, "")
	st, d = putWorkflow(t, e, bk, gatedW1("/opt/checks/gate.sh"),
		map[string]string{"Authorization": "Bearer " + agentSess.ID})
	wantEnv(t, st, d, http.StatusForbidden, model.CodeForbidden)

	// Token route: granted, exactly like the operator token (LIA-400:
	// the token routes' admin rule is the shared token or the locked
	// operator kind — the session rides the same class).
	st, d = e.do(t, "POST", "/api/v1/agents/other/token",
		map[string]string{"Authorization": "Bearer " + sess.ID}, nil)
	var issued model.TokenResult
	if st != http.StatusCreated || json.Unmarshal(d, &issued) != nil || issued.Token == "" {
		t.Fatalf("operator session on the token route: %d %s", st, d)
	}
}

// TestSessionSharedKind — a shared-token login stores the shared class:
// without X-Agent the subject is "shared"; with X-Agent the subject is
// frozen to that agent (and ignored on later requests). The listing is
// the full set (the shared class sees all sessions). In non-strict mode
// the shared class touches work routes, as the shared token does.
func TestSessionSharedKind(t *testing.T) {
	e := newItEnv(t)

	// No X-Agent: subject shared.
	shared := exchange(t, e, itToken, "")
	if shared.Subject != "shared" || shared.Kind != "shared" {
		t.Fatalf("shared-kind login (no X-Agent) = %q/%q, want shared/shared",
			shared.Subject, shared.Kind)
	}
	agent, kind := meWith(t, e, shared.ID)
	if agent != "" || kind != "shared" {
		t.Fatalf("me with the shared session = %q/%q, want \"\"/shared", agent, kind)
	}

	// Work route in non-strict mode: the shared class reads the board,
	// as the shared token does. One board + task for the whole test.
	task := makeBoardTask(t, e)
	st, d := e.do(t, "GET", "/api/v1/boards/tokb/tasks",
		map[string]string{"Authorization": "Bearer " + shared.ID}, nil)
	if st != http.StatusOK {
		t.Fatalf("work route with the shared session: %d %s", st, d)
	}

	// With X-Agent: the subject is frozen at login, and later X-Agent
	// headers are ignored.
	frozen := exchange(t, e, itToken, "alice")
	if frozen.Subject != "alice" || frozen.Kind != "shared" {
		t.Fatalf("shared-kind login (X-Agent alice) = %q/%q, want alice/shared",
			frozen.Subject, frozen.Kind)
	}
	agent, _ = meWith(t, e, frozen.ID)
	_ = agent
	// me does not take headers here; pin the freeze through a mutation
	// instead: the work route acts as the frozen subject, not the
	// header's impostor.
	st, d = e.do(t, "PATCH", "/api/v1/boards/tokb/tasks/"+task,
		map[string]string{"Authorization": "Bearer " + frozen.ID, "X-Agent": "impostor"},
		[]byte(`{"status":"ready","version":1}`))
	if st != http.StatusOK {
		t.Fatalf("work route with the frozen session: %d %s", st, d)
	}
	// The freeze pinned: the move's event carries the frozen subject
	// (alice), never the request's X-Agent (impostor).
	st, d = e.do(t, "GET", "/api/v1/events?board=tokb",
		map[string]string{"Authorization": "Bearer " + itToken}, nil)
	if st != http.StatusOK {
		t.Fatalf("events: %d %s", st, d)
	}
	var ep model.EventsPage
	if err := json.Unmarshal(d, &ep); err != nil {
		t.Fatalf("events body: %v\n%s", err, d)
	}
	var last *model.Event
	for i := range ep.Items {
		if ep.Items[i].Kind == model.EventTaskMoved {
			last = &ep.Items[i]
		}
	}
	if last == nil || last.Actor != "alice" {
		t.Fatalf("the frozen session's move must carry alice, not the X-Agent impostor: %+v", last)
	}

	// The listing (shared class): every session on the server.
	views, st := listSessionViews(t, e, map[string]string{"Authorization": "Bearer " + itToken})
	if st != http.StatusOK {
		t.Fatalf("shared listing status %d", st)
	}
	if len(views) != 2 {
		t.Fatalf("shared listing = %d items, want 2 (shared + alice)", len(views))
	}
	// The credential never appears in a listing: the prefix only.
	for _, v := range views {
		if v.IDPrefix == shared.ID || v.IDPrefix == frozen.ID {
			t.Fatalf("listing exposed the full session id %q", v.IDPrefix)
		}
	}
}

// TestSessionExpiryPrune — an expired session is refused (401 class) and
// pruned on sight: the row is gone from the listing after the refusal.
func TestSessionExpiryPrune(t *testing.T) {
	e := newItEnv(t)

	tok := issueToken(t, e, "worker")
	sess := exchange(t, e, tok, "")

	// Expire the row directly: the test opens the server's own database
	// file (e.dbPath — the env exposes it; a fresh t.TempDir() would not be it,
	// and store.Open migrates whatever file it opens).
	db, err := store.Open(e.dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	if _, err := db.ExecContext(context.Background(),
		`UPDATE sessions SET expires_at = ? WHERE id_hash = ?`,
		past, store.HashToken(sess.ID)); err != nil {
		t.Fatalf("expire row: %v", err)
	}

	// Refused: 401 class.
	st, d := e.do(t, "GET", "/api/v1/me",
		map[string]string{"Authorization": "Bearer " + sess.ID}, nil)
	wantEnv(t, st, d, http.StatusUnauthorized, model.CodeAuthRequired)

	// Pruned on sight: the shared listing no longer shows it.
	views, _ := listSessionViews(t, e, map[string]string{"Authorization": "Bearer " + itToken})
	if len(views) != 0 {
		t.Fatalf("expired session still listed after the refusal: %+v", views)
	}
}

// TestSessionRevoke — revocation kills the session immediately: the next
// request with it is a 401. The session's own subject revokes its own
// session; another subject's session is refused (403); an unknown id is
// 404; the shared class revokes anything.
func TestSessionRevoke(t *testing.T) {
	e := newItEnv(t)

	tok := issueToken(t, e, "worker")
	sess := exchange(t, e, tok, "")
	otherTok := issueToken(t, e, "other")
	other := exchange(t, e, otherTok, "")

	// A different subject is refused (403 FORBIDDEN).
	st, d := e.do(t, "DELETE", "/api/v1/sessions/"+other.ID,
		map[string]string{"Authorization": "Bearer " + sess.ID}, nil)
	wantEnv(t, st, d, http.StatusForbidden, model.CodeForbidden)

	// The shared class revokes another subject's session.
	st, d = e.do(t, "DELETE", "/api/v1/sessions/"+other.ID,
		map[string]string{"Authorization": "Bearer " + itToken}, nil)
	if st != http.StatusNoContent {
		t.Fatalf("shared revoke: %d %s", st, d)
	}
	// Killed immediately: the next request with it is a 401.
	st, d = e.do(t, "GET", "/api/v1/me",
		map[string]string{"Authorization": "Bearer " + other.ID}, nil)
	wantEnv(t, st, d, http.StatusUnauthorized, model.CodeAuthRequired)

	// An unknown id is 404.
	st, d = e.do(t, "DELETE", "/api/v1/sessions/sess_doesnotexist00000000000000000000",
		map[string]string{"Authorization": "Bearer " + itToken}, nil)
	wantEnv(t, st, d, http.StatusNotFound, model.CodeNotFound)

	// The session's own subject revokes its own session (sign-out).
	st, d = e.do(t, "DELETE", "/api/v1/sessions/"+sess.ID,
		map[string]string{"Authorization": "Bearer " + sess.ID}, nil)
	if st != http.StatusNoContent {
		t.Fatalf("self revoke: %d %s", st, d)
	}
	st, d = e.do(t, "GET", "/api/v1/me",
		map[string]string{"Authorization": "Bearer " + sess.ID}, nil)
	wantEnv(t, st, d, http.StatusUnauthorized, model.CodeAuthRequired)
}

// TestSessionStrictMode — in strict mode the shared class (token or
// session) is admin-only: the shared session signs in (the exchange is
// an admin route) but cannot touch work routes; a locked (agent-kind)
// session works on work routes, as its token does.
func TestSessionStrictMode(t *testing.T) {
	e := newItEnvWithStrict(t, true)

	// Sign-in with the shared token succeeds (admin route).
	shared := exchange(t, e, itToken, "")
	if shared.Subject != "shared" {
		t.Fatalf("strict shared login = %q, want shared", shared.Subject)
	}

	// Work route: refused (the shared class is admin-only in strict mode).
	st, d := e.do(t, "GET", "/api/v1/boards",
		map[string]string{"Authorization": "Bearer " + shared.ID}, nil)
	wantEnv(t, st, d, http.StatusUnauthorized, model.CodeAuthRequired)

	// Admin route: granted, as for the shared token itself.
	st, d = e.do(t, "GET", "/api/v1/agents/tokens",
		map[string]string{"Authorization": "Bearer " + shared.ID}, nil)
	if st != http.StatusOK {
		t.Fatalf("admin route with the shared session: %d %s", st, d)
	}

	// A locked (agent-kind) session works on work routes in strict mode,
	// exactly like its token.
	tok := issueToken(t, e, "worker")
	sess := exchange(t, e, tok, "")
	st, d = e.do(t, "GET", "/api/v1/boards",
		map[string]string{"Authorization": "Bearer " + sess.ID}, nil)
	if st != http.StatusOK {
		t.Fatalf("work route with the agent-kind session in strict mode: %d %s", st, d)
	}
}
