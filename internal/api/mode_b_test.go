// SPDX-License-Identifier: AGPL-3.0-only

// mode_b_test.go — the mode B acceptance pins (M12 #3, LIA-153,
// docs/product-direction.md §5): account create/verify, an account
// issues an agent token on the board it owns, a non-member is refused
// (403 class), the token is a locked identity, a no-account deployment
// is byte-for-byte mode A, the account routes are the admin surface
// (shared token only — strict mode included), and the delete refusal
// while an account owns boards.
package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// mbCreateAccount creates a mode B account through the admin surface
// (the shared token, the operator's bootstrap) and returns the raw
// token (printed exactly once).
func mbCreateAccount(t *testing.T, e *itEnv, name string) string {
	t.Helper()
	st, data := e.do(t, "POST", "/api/v1/accounts", itHeaders("setup"),
		jsonBody(t, map[string]any{"name": name}))
	if st != http.StatusCreated {
		t.Fatalf("create account %s: %d %s", name, st, data)
	}
	var res model.AccountResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("account create body: %v\n%s", err, data)
	}
	if res.Name != name || res.Token == "" {
		t.Fatalf("account create result = %+v", res)
	}
	return res.Token
}

// mbHeaders builds an authenticated header set for a personal token
// (agent or account); "" omits X-Agent.
func mbHeaders(token, agent string) map[string]string {
	h := map[string]string{"Authorization": "Bearer " + token}
	if agent != "" {
		h["X-Agent"] = agent
	}
	return h
}

func TestModeBAccountLifecycle(t *testing.T) {
	e := newItEnv(t)

	// The admin surface is the operator's bootstrap: shared token,
	// the actor stamped.
	token := mbCreateAccount(t, e, "alice")

	// One principal's credential must not mint another's: the
	// account's own locked token is refused on the admin surface.
	st, data := e.do(t, "POST", "/api/v1/accounts", mbHeaders(token, "impersonator"),
		jsonBody(t, map[string]any{"name": "eve"}))
	wantEnv(t, st, data, http.StatusForbidden, model.CodeForbidden)

	// The list shows the token state and owned boards — the raw token
	// never appears.
	st, data = e.do(t, "GET", "/api/v1/accounts", itHeaders(""), nil)
	if st != http.StatusOK {
		t.Fatalf("list accounts: %d %s", st, data)
	}
	var page struct {
		Items []model.Account `json:"items"`
	}
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("account list body: %v\n%s", err, data)
	}
	if len(page.Items) != 1 || page.Items[0].Name != "alice" || !page.Items[0].HasToken || len(page.Items[0].Boards) != 0 {
		t.Fatalf("account list = %+v", page.Items)
	}
	if strings.Contains(string(data), token) {
		t.Fatalf("the raw token must not appear in the list: %s", data)
	}
	st, data = e.do(t, "GET", "/api/v1/accounts", mbHeaders(token, "alice"), nil)
	wantEnv(t, st, data, http.StatusForbidden, model.CodeForbidden)
}

func TestModeBAccountOwnsBoardAndIssuesAgentToken(t *testing.T) {
	e := newItEnv(t)
	token := mbCreateAccount(t, e, "alice")

	// The account creates a board through its own token, with a
	// foreign X-Agent: the locked identity means the account (not the
	// header) is the actor, and the board is owned by it.
	st, data := e.do(t, "POST", "/api/v1/boards", mbHeaders(token, "intruder"),
		jsonBody(t, map[string]any{"name": "MB", "key": "mb"}))
	if st != http.StatusCreated {
		t.Fatalf("account creates board: %d %s", st, data)
	}
	var b model.Board
	if err := json.Unmarshal(data, &b); err != nil {
		t.Fatalf("board body: %v\n%s", err, data)
	}
	if b.Owner != "alice" {
		t.Fatalf("the account's board is owned by it; owner = %q", b.Owner)
	}

	// GetBoard fills the owner on the read face.
	st, data = e.do(t, "GET", "/api/v1/boards/mb", mbHeaders(token, ""), nil)
	if st != http.StatusOK {
		t.Fatalf("get mb: %d %s", st, data)
	}
	b = model.Board{}
	if err := json.Unmarshal(data, &b); err != nil {
		t.Fatalf("board body: %v\n%s", err, data)
	}
	if b.Owner != "alice" {
		t.Fatalf("get mb owner = %q, want alice", b.Owner)
	}

	// The board log carries the board-owned event, stamped by the
	// account.
	st, data = e.do(t, "GET", "/api/v1/events?board=mb&kind=board-owned&tail=5", itHeaders(""), nil)
	if st != http.StatusOK {
		t.Fatalf("events: %d %s", st, data)
	}
	var evPage struct {
		Items []model.Event `json:"items"`
	}
	if err := json.Unmarshal(data, &evPage); err != nil {
		t.Fatalf("events body: %v\n%s", err, data)
	}
	if len(evPage.Items) != 1 || evPage.Items[0].Actor != "alice" {
		t.Fatalf("board-owned event = %+v", evPage.Items)
	}

	// The account is not in the roster (the liveness-skip law: a
	// human, not a worker).
	st, data = e.do(t, "GET", "/api/v1/who", itHeaders(""), nil)
	if st != http.StatusOK {
		t.Fatalf("who: %d %s", st, data)
	}
	var who struct {
		Items []struct {
			Agent string `json:"agent"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &who); err != nil {
		t.Fatalf("who body: %v\n%s", err, data)
	}
	for _, it := range who.Items {
		if it.Agent == "alice" {
			t.Fatalf("an account must not appear in the roster: %+v", who.Items)
		}
	}

	// The owner issues an agent token on its board (?board= ACL, the
	// owner path).
	st, data = e.do(t, "POST", "/api/v1/agents/w1/token?board=mb", mbHeaders(token, ""), nil)
	if st != http.StatusCreated {
		t.Fatalf("owner issues agent token: %d %s", st, data)
	}
	var tr model.TokenResult
	if err := json.Unmarshal(data, &tr); err != nil {
		t.Fatalf("token body: %v\n%s", err, data)
	}
	if tr.Agent != "w1" || tr.Token == "" {
		t.Fatalf("agent token result = %+v", tr)
	}
	// The issued token works on the work routes (the pairing end
	// state).
	st, _ = e.do(t, "GET", "/api/v1/boards", mbHeaders(tr.Token, ""), nil)
	if st != http.StatusOK {
		t.Fatalf("issued agent token must work on the work routes: %d", st)
	}
}

func TestModeBTokenACLMembers(t *testing.T) {
	e := newItEnv(t)
	tokA := mbCreateAccount(t, e, "alice")
	tokB := mbCreateAccount(t, e, "bob")

	// alice owns mb, bob owns mb2, and ma is a mode A board (the
	// shared token creates unowned boards).
	for _, spec := range []struct{ token, agent, key string }{
		{tokA, "alice", "mb"}, {tokB, "bob", "mb2"},
	} {
		st, data := e.do(t, "POST", "/api/v1/boards", mbHeaders(spec.token, spec.agent),
			jsonBody(t, map[string]any{"name": spec.key, "key": spec.key}))
		if st != http.StatusCreated {
			t.Fatalf("%s creates %s: %d %s", spec.agent, spec.key, st, data)
		}
	}
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders("setup"),
		jsonBody(t, map[string]any{"name": "ma", "key": "ma"}))
	if st != http.StatusCreated {
		t.Fatalf("mode A board: %d %s", st, data)
	}

	// The owner admits itself.
	st, data = e.do(t, "POST", "/api/v1/agents/w1/token?board=mb", mbHeaders(tokA, "alice"), nil)
	if st != http.StatusCreated {
		t.Fatalf("owner issues on its board: %d %s", st, data)
	}
	var tr model.TokenResult
	if err := json.Unmarshal(data, &tr); err != nil {
		t.Fatalf("token body: %v\n%s", err, data)
	}

	// A non-member is refused (403 class) — the acceptance core.
	// The shared-token holder:
	if st, data := e.do(t, "POST", "/api/v1/agents/w2/token?board=mb", itHeaders("setup"), nil); st != http.StatusForbidden {
		t.Fatalf("shared token on an owned board: %d %s, want 403", st, data)
	}
	// Another account:
	if st, data := e.do(t, "POST", "/api/v1/agents/w2/token?board=mb", mbHeaders(tokB, "bob"), nil); st != http.StatusForbidden {
		t.Fatalf("non-owner account on an owned board: %d %s, want 403", st, data)
	}
	// An agent token:
	if st, data := e.do(t, "POST", "/api/v1/agents/w2/token?board=mb", mbHeaders(tr.Token, "w1"), nil); st != http.StatusForbidden {
		t.Fatalf("agent token on an owned board: %d %s, want 403", st, data)
	}

	// A mode A board (no owner): the mode A rule — the shared token
	// admits, a locked credential is refused.
	if st, data := e.do(t, "POST", "/api/v1/agents/w9/token?board=ma", itHeaders("setup"), nil); st != http.StatusCreated {
		t.Fatalf("shared token on a mode A board: %d %s", st, data)
	}
	if st, data := e.do(t, "POST", "/api/v1/agents/w9/token?board=ma", mbHeaders(tokA, "alice"), nil); st != http.StatusForbidden {
		t.Fatalf("account token on a mode A board: %d %s, want 403 (locked)", st, data)
	}
	// No board named at all: the mode A rule, exactly as today.
	if st, data := e.do(t, "POST", "/api/v1/agents/w9/token", itHeaders("setup"), nil); st != http.StatusCreated {
		t.Fatalf("shared token without a board: %d %s", st, data)
	}
	if st, data := e.do(t, "POST", "/api/v1/agents/w9/token", mbHeaders(tokA, "alice"), nil); st != http.StatusForbidden {
		t.Fatalf("account token without a board: %d %s, want 403", st, data)
	}

	// The list route rides the same ACL.
	if st, data := e.do(t, "GET", "/api/v1/agents/tokens?board=mb", mbHeaders(tokA, "alice"), nil); st != http.StatusOK {
		t.Fatalf("owner lists its board's tokens: %d %s", st, data)
	}
	if st, data := e.do(t, "GET", "/api/v1/agents/tokens?board=mb", itHeaders("setup"), nil); st != http.StatusForbidden {
		t.Fatalf("shared token lists an owned board's tokens: %d %s, want 403", st, data)
	}
	// The revoke route rides the same ACL.
	if st, data := e.do(t, "DELETE", "/api/v1/agents/w1/token?board=mb", mbHeaders(tokA, "alice"), nil); st != http.StatusNoContent {
		t.Fatalf("owner revokes on its board: %d %s", st, data)
	}
	if st, data := e.do(t, "DELETE", "/api/v1/agents/w1/token?board=mb", itHeaders("setup"), nil); st != http.StatusForbidden {
		t.Fatalf("shared token revokes on an owned board: %d %s, want 403", st, data)
	}
}

func TestModeAByteForByte(t *testing.T) {
	e := newItEnv(t)

	// No accounts: the account surface is an empty list, the board
	// JSON carries no owner, and the token route, and the token routes take
	// the shared token — byte-for-byte mode A.
	st, data := e.do(t, "GET", "/api/v1/accounts", itHeaders(""), nil)
	if st != http.StatusOK {
		t.Fatalf("accounts: %d %s", st, data)
	}
	var page struct {
		Items []model.Account `json:"items"`
	}
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("account list body: %v\n%s", err, data)
	}
	if page.Items == nil || len(page.Items) != 0 {
		t.Fatalf("a no-account deployment lists no accounts: %+v", page.Items)
	}

	st, data = e.do(t, "POST", "/api/v1/boards", itHeaders("setup"),
		jsonBody(t, map[string]any{"name": "ma", "key": "ma"}))
	if st != http.StatusCreated {
		t.Fatalf("create mode A board: %d %s", st, data)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("board body: %v\n%s", err, data)
	}
	if _, ok := m["owner"]; ok {
		t.Fatalf("a mode A board JSON must not carry owner: %s", data)
	}

	// The token routes: the shared token works; a locked personal
	// token is refused (the mode A rule, unchanged).
	st, data = e.do(t, "POST", "/api/v1/agents/w1/token", itHeaders("setup"), nil)
	if st != http.StatusCreated {
		t.Fatalf("shared token issues: %d %s", st, data)
	}
	var tr model.TokenResult
	if err := json.Unmarshal(data, &tr); err != nil {
		t.Fatalf("token body: %v\n%s", err, data)
	}
	if st, data := e.do(t, "POST", "/api/v1/agents/w2/token", mbHeaders(tr.Token, "w1"), nil); st != http.StatusForbidden {
		t.Fatalf("agent token on the mode A token route: %d %s, want 403", st, data)
	}
}

func TestModeBStrictTokensAdminSurface(t *testing.T) {
	e := newItEnvWithStrict(t, true)

	// Admin surface under strict mode: the shared token issues an
	// agent token and creates an account.
	st, data := e.do(t, "POST", "/api/v1/agents/w1/token", itHeaders("setup"), nil)
	if st != http.StatusCreated {
		t.Fatalf("shared token on the admin surface: %d %s", st, data)
	}
	var tr model.TokenResult
	if err := json.Unmarshal(data, &tr); err != nil {
		t.Fatalf("token body: %v\n%s", err, data)
	}
	token := mbCreateAccount(t, e, "alice")

	// A locked personal token (account or agent) is refused on every
	// account route.
	for _, call := range []struct {
		method, path string
		token        string
	}{{"POST", "/api/v1/accounts", token},
		{"GET", "/api/v1/accounts", token},
		{"DELETE", "/api/v1/accounts/alice/token", token},
		{"DELETE", "/api/v1/accounts/alice", token},
		{"POST", "/api/v1/accounts", tr.Token},
		{"GET", "/api/v1/accounts", tr.Token}} {
		st, data := e.do(t, call.method, call.path, mbHeaders(call.token, "x"), nil)
		wantEnv(t, st, data, http.StatusForbidden, model.CodeForbidden)
	}

	// Work routes: the locked tokens (agent AND account) are the mode
	// B public path under strict mode.
	if st, data := e.do(t, "GET", "/api/v1/boards", mbHeaders(tr.Token, "w1"), nil); st != http.StatusOK {
		t.Fatalf("agent token on a work route: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards", mbHeaders(token, "alice"),
		jsonBody(t, map[string]any{"name": "mb", "key": "mb"}))
	if st != http.StatusCreated {
		t.Fatalf("account creates board (strict): %d %s", st, data)
	}
	if st, data := e.do(t, "GET", "/api/v1/boards/mb", mbHeaders(token, "alice"), nil); st != http.StatusOK {
		t.Fatalf("account reads its board (strict): %d %s", st, data)
	}
	// The shared token is gone from the work routes (strict mode,
	// unchanged by LIA-153: the law is 401 AUTH_REQUIRED — the
	// credential is admitted nowhere but the admin surface).
	if st, data := e.do(t, "GET", "/api/v1/boards", itHeaders("setup"), nil); st != http.StatusUnauthorized {
		t.Fatalf("shared token on a work route (strict): %d %s, want 401", st, data)
	}
}

func TestModeBTokenAndDeleteLifecycle(t *testing.T) {
	e := newItEnv(t)
	tokenA := mbCreateAccount(t, e, "alice")
	mbCreateAccount(t, e, "bob")

	// alice owns a board; bob does not.
	st, data := e.do(t, "POST", "/api/v1/boards", mbHeaders(tokenA, "alice"),
		jsonBody(t, map[string]any{"name": "mb", "key": "mb"}))
	if st != http.StatusCreated {
		t.Fatalf("alice creates mb: %d %s", st, data)
	}

	// Delete refused while it owns boards (409 class), naming the
	// board.
	st, data = e.do(t, "DELETE", "/api/v1/accounts/alice", itHeaders("setup"), nil)
	wantEnv(t, st, data, http.StatusConflict, model.CodeConflict)
	if !strings.Contains(string(data), "mb") {
		t.Fatalf("the refusal must name the owned board: %s", data)
	}

	// The revoke path: the token stops, the row survives.
	st, _ = e.do(t, "DELETE", "/api/v1/accounts/alice/token", itHeaders("setup"), nil)
	if st != http.StatusNoContent {
		t.Fatalf("revoke alice: %d", st)
	}
	st, _ = e.do(t, "GET", "/api/v1/who", mbHeaders(tokenA, "alice"), nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("a revoked token must not authenticate: %d", st)
	}
	// The account list now shows alice tokenless.
	st, data = e.do(t, "GET", "/api/v1/accounts", itHeaders(""), nil)
	if st != http.StatusOK {
		t.Fatalf("list after revoke: %d %s", st, data)
	}
	var list struct {
		Items []model.Account `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatalf("account list body: %v\n%s", err, data)
	}
	if len(list.Items) != 2 {
		t.Fatalf("list after revoke = %+v, want alice (tokenless) + bob", list.Items)
	}
	var aliceRow *model.Account
	for i := range list.Items {
		if list.Items[i].Name == "alice" {
			aliceRow = &list.Items[i]
		}
	}
	if aliceRow == nil || aliceRow.HasToken {
		t.Fatalf("alice must be tokenless after revoke: %+v", list.Items)
	}

	// Revoking an unknown account: 404.
	st, data = e.do(t, "DELETE", "/api/v1/accounts/nobody/token", itHeaders("setup"), nil)
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)

	// Delete the boardless account: 204; again: 404.
	st, _ = e.do(t, "DELETE", "/api/v1/accounts/bob", itHeaders("setup"), nil)
	if st != http.StatusNoContent {
		t.Fatalf("delete boardless account: %d", st)
	}
	st, data = e.do(t, "DELETE", "/api/v1/accounts/bob", itHeaders("setup"), nil)
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)
}
