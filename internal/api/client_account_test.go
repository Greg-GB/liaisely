// SPDX-License-Identifier: AGPL-3.0-only

// client_account_test.go — the Remote client's mode B surface (M12 #3,
// LIA-153): the four account methods and the board-parameterized token
// routes, over real HTTP against the live server. The server half of the
// pair is pinned by mode_b_test.go; this pins the client half (the query
// encoding, the decodes, the error mapping).
package api_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

func TestRemoteAccountMethods(t *testing.T) {
	e := newItEnv(t)
	ctx := context.Background()
	c := api.NewRemote(e.ts.URL, itToken, itAgent)

	// create: the token is returned exactly once.
	res, err := c.CreateAccount(ctx, "alice")
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if res.Name != "alice" || !strings.HasPrefix(res.Token, "lia_") {
		t.Fatalf("create result = %+v", res)
	}

	// list: one row with token state, never the raw token.
	accts, err := c.ListAccounts(ctx)
	if err != nil {
		t.Fatalf("ListAccounts: %v", err)
	}
	if len(accts) != 1 || accts[0].Name != "alice" || !accts[0].HasToken {
		t.Fatalf("list = %+v", accts)
	}

	// board-parameterized token routes: a board WITHOUT an owner keeps
	// the mode A rule (shared token admitted), so the queries round-trip.
	tr, err := c.AddAgentToken(ctx, "w1", "", "mb")
	if err != nil {
		t.Fatalf("AddAgentToken (board param): %v", err)
	}
	if tr.Agent != "w1" || tr.Token == "" {
		t.Fatalf("add result = %+v", tr)
	}
	toks, err := c.ListAgentTokens(ctx, "mb")
	if err != nil {
		t.Fatalf("ListAgentTokens (board param): %v", err)
	}
	// The shared-token call's liveness touch registers the client's
	// agent (it-agent) tokenless: filter, don't count.
	var w1 *model.TokenInfo
	for i := range toks {
		if toks[i].Agent == "w1" {
			w1 = &toks[i]
		}
	}
	if w1 == nil || !w1.HasToken {
		t.Fatalf("list tokens = %+v (want w1 with token)", toks)
	}
	if err := c.RevokeAgentToken(ctx, "w1", "mb"); err != nil {
		t.Fatalf("RevokeAgentToken (board param): %v", err)
	}
	if err := c.RevokeAgentToken(ctx, "nobody", ""); err == nil {
		t.Fatal("revoke of an unregistered agent: expected NOT_FOUND")
	}

	// delete while it owns boards: CONFLICT (ownership is security
	// state). bob creates a board with his own token, then his delete
	// is refused.
	resB, err := c.CreateAccount(ctx, "bob")
	if err != nil {
		t.Fatalf("CreateAccount bob: %v", err)
	}
	st, data := e.do(t, "POST", "/api/v1/boards", mbHeaders(resB.Token, ""),
		jsonBody(t, map[string]any{"key": "mb2"}))
	if st != http.StatusCreated {
		t.Fatalf("bob creates mb2: %d %s", st, data)
	}
	var me *model.Error
	err = c.DeleteAccount(ctx, "bob")
	if err == nil || !errors.As(err, &me) || me.Code != model.CodeConflict {
		t.Fatalf("delete of an owning account: %v, want CONFLICT", err)
	}

	// delete of the non-owning account: 204.
	if err := c.DeleteAccount(ctx, "alice"); err != nil {
		t.Fatalf("delete alice (owns nothing): %v", err)
	}

	// delete unknown: NOT_FOUND.
	err = c.DeleteAccount(ctx, "nobody")
	if err == nil || !errors.As(err, &me) || me.Code != model.CodeNotFound {
		t.Fatalf("delete unknown: %v, want NOT_FOUND", err)
	}

	// revoke the surviving account's token; the row survives.
	if err := c.RevokeAccountToken(ctx, "bob"); err != nil {
		t.Fatalf("RevokeAccountToken: %v", err)
	}
	accts, err = c.ListAccounts(ctx)
	if err != nil {
		t.Fatalf("ListAccounts after revoke: %v", err)
	}
	if len(accts) != 1 || accts[0].Name != "bob" || accts[0].HasToken {
		t.Fatalf("after revoke = %+v (want bob, token-less)", accts)
	}
}
