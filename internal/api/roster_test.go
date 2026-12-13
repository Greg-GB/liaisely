// SPDX-License-Identifier: AGPL-3.0-only

// roster_test.go — the board's read-only token roster on the wire
// (M13, LIA-324): GET /api/v1/boards/{key}/roster is the UNION of the
// board's agents (per-board liveness, the held task) and the token
// inventory (kind, has_token, issued_at) — and NO token value or hash
// ever appears in the response (the secret pin: a minted token's raw
// value must not be findable in the body).
package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

func rosterItem(t *testing.T, data []byte, name string) *model.RosterItem {
	t.Helper()
	var page model.RosterPage
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("decode roster page: %v", err)
	}
	for i := range page.Items {
		if page.Items[i].Name == name {
			return &page.Items[i]
		}
	}
	t.Fatalf("roster missing %q: %+v", name, page.Items)
	return nil
}

func TestRosterSurface(t *testing.T) {
	e := newItEnv(t)

	// The board: itAgent's create stamps its touch; alice touches it with
	// a task; dan holds a token but NEVER touches the board.
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		[]byte(`{"name": "ro"}`))
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/ro/tasks", itHeaders("alice"),
		[]byte(`{"title": "a task"}`))
	if st != http.StatusCreated {
		t.Fatalf("alice task: %d %s", st, data)
	}

	// Mint tokens for alice (board toucher) and dan (never touched). The
	// raw values are the secret pin: they must not appear below.
	var aliceTok, danTok string
	for _, name := range []string{"alice", "dan"} {
		st, data := e.do(t, "POST", "/api/v1/agents/"+name+"/token",
			itHeaders(itAgent), nil)
		if st != http.StatusOK && st != http.StatusCreated {
			t.Fatalf("token %s: %d %s", name, st, data)
		}
		var tr model.TokenResult
		if err := json.Unmarshal(data, &tr); err != nil {
			t.Fatalf("decode token result: %v", err)
		}
		if name == "alice" {
			aliceTok = tr.Token
		} else {
			danTok = tr.Token
		}
	}

	st, data = e.do(t, "GET", "/api/v1/boards/ro/roster", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("roster: %d %s", st, data)
	}
	body := string(data)

	// The secret pin: no minted value anywhere in the body, and no
	// field that carries a token (the inventory is the TokenInfo
	// projection: has_token + issued_at only).
	if strings.Contains(body, aliceTok) || strings.Contains(body, danTok) {
		t.Fatalf("roster body carries a raw token value — secret leak: %s", body)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode roster as object: %v", err)
	}
	if _, ok := raw["token"]; ok {
		t.Fatalf("roster body has a `token` field: %s", body)
	}

	// alice: touched the board (alive, last_seen) AND holds a token.
	a := rosterItem(t, data, "alice")
	if !a.Alive || a.LastSeen == nil {
		t.Fatalf("alice not live on the board: %+v", a)
	}
	if !a.HasToken || a.IssuedAt == nil {
		t.Fatalf("alice's token metadata missing: %+v", a)
	}
	if a.Kind != string(model.AgentKindAgent) {
		t.Fatalf("alice kind = %q, want %q", a.Kind, model.AgentKindAgent)
	}

	// dan: token holder that never touched the board — present (the
	// credential is the point), liveness absent.
	d := rosterItem(t, data, "dan")
	if d.Alive || d.LastSeen != nil {
		t.Fatalf("dan has board liveness (he never touched it): %+v", d)
	}
	if !d.HasToken || d.IssuedAt == nil {
		t.Fatalf("dan's token metadata missing: %+v", d)
	}

	// itAgent: touched the board (via the create), no personal token.
	i := rosterItem(t, data, itAgent)
	if !i.Alive || i.HasToken {
		t.Fatalf("itAgent wrong: %+v", i)
	}

	// Name-sorted (stable for the page).
	var page model.RosterPage
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("decode roster page: %v", err)
	}
	for k := 1; k < len(page.Items); k++ {
		if page.Items[k-1].Name >= page.Items[k].Name {
			t.Fatalf("roster not name-sorted: %v", page.Items)
		}
	}

	// Unknown board: the canonical NOT_FOUND envelope.
	st, data = e.do(t, "GET", "/api/v1/boards/nope/roster", itHeaders(itAgent), nil)
	if st != http.StatusNotFound {
		t.Fatalf("roster nope: %d %s, want 404", st, data)
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if env.Error.Code != model.CodeNotFound {
		t.Fatalf("envelope code = %q, want %q", env.Error.Code, model.CodeNotFound)
	}
}
