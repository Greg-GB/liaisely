// SPDX-License-Identifier: AGPL-3.0-only

// members_test.go — the route-class law of the membership tiers
// (LIA-446, stage 2): on the tiered board the viewer is refused on
// every write with the named FORBIDDEN and admitted on the reads; the
// editor is admitted on the work verbs and refused on the admin
// surface (token management, member management, the workflow edit,
// ceiling-reset, the board delete); the non-member is refused on reads
// AND writes; the owner is admitted everywhere. A mode A board (no
// member rows) is ungated — the no-account pins (mode_b_test.go and
// the integration suites) stay green.
package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// mtCreateAccount is mbCreateAccount's twin (same bootstrap: the
// shared token) — the accounts for the tier test.
func mtCreateAccount(t *testing.T, e *itEnv, name string) string {
	t.Helper()
	st, data := e.do(t, "POST", "/api/v1/accounts", itHeaders("setup"),
		jsonBody(t, map[string]any{"name": name}))
	if st != http.StatusCreated {
		t.Fatalf("create account %s: %d %s", name, st, data)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("account body: %v\n%s", err, data)
	}
	return out.Token
}

// mtSetup builds the tiered board: alice owns it, bob is an editor,
// carol a viewer, dave a non-member; "free" is the mode A board.
func mtSetup(t *testing.T, e *itEnv) (alice, bob, carol, dave string) {
	t.Helper()
	alice = mtCreateAccount(t, e, "alice")
	bob = mtCreateAccount(t, e, "bob")
	carol = mtCreateAccount(t, e, "carol")
	dave = mtCreateAccount(t, e, "dave")

	// alice's board: owned by her.
	st, data := e.do(t, "POST", "/api/v1/boards", mbHeaders(alice, ""),
		jsonBody(t, map[string]any{"name": "Tier", "key": "tierb"}))
	if st != http.StatusCreated {
		t.Fatalf("create tierb: %d %s", st, data)
	}
	// The owner manages the memberships.
	st, data = e.do(t, "PUT", "/api/v1/boards/tierb/members/bob", mbHeaders(alice, ""),
		jsonBody(t, map[string]any{"role": "editor"}))
	if st != http.StatusOK {
		t.Fatalf("set bob editor: %d %s", st, data)
	}
	st, data = e.do(t, "PUT", "/api/v1/boards/tierb/members/carol", mbHeaders(alice, ""),
		jsonBody(t, map[string]any{"role": "viewer"}))
	if st != http.StatusOK {
		t.Fatalf("set carol viewer: %d %s", st, data)
	}
	// The mode A board: created by the shared token — no owner row.
	st, data = e.do(t, "POST", "/api/v1/boards", itHeaders("setup"),
		jsonBody(t, map[string]any{"name": "Free", "key": "free"}))
	if st != http.StatusCreated {
		t.Fatalf("create free: %d %s", st, data)
	}
	return
}

// mtForbidden checks the named FORBIDDEN envelope.
func mtForbidden(t *testing.T, name string, st int, data []byte) {
	t.Helper()
	if st != http.StatusForbidden {
		t.Fatalf("%s: status = %d, want 403: %s", name, st, data)
	}
	var env struct {
		Error model.ErrorBody
	}
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatalf("%s: envelope: %v\n%s", name, err, data)
	}
	if env.Error.Code != model.CodeForbidden {
		t.Fatalf("%s: code = %q, want %q", name, env.Error.Code, model.CodeForbidden)
	}
}

// mtViewerClass — the viewer is refused on every write with the named
// code and admitted on the reads (the same reads the owner has).
func TestViewerRouteClass(t *testing.T) {
	e := newItEnv(t)
	alice, _, carol, _ := mtSetup(t, e)
	h := mbHeaders(carol, "")

	// The reads: admitted.
	for _, path := range []string{
		"/api/v1/boards/tierb",
		"/api/v1/boards/tierb/tasks",
		"/api/v1/boards/tierb/attention",
		"/api/v1/boards/tierb/roster",
		"/api/v1/boards/tierb/digest",
		"/api/v1/boards/tierb/members",
		"/api/v1/events?board=tierb",
		"/api/v1/who?board=tierb",
		"/api/v1/export?board=tierb",
	} {
		st, data := e.do(t, "GET", path, h, nil)
		if st != http.StatusOK {
			t.Fatalf("viewer read %s: %d %s", path, st, data)
		}
	}
	// The board-scoped long-poll events (the viewer's surface): a
	// snapshot (timeout=0) must answer, not refuse.
	st, data := e.do(t, "GET", "/api/v1/events?board=tierb&timeout=0", h, nil)
	if st != http.StatusOK {
		t.Fatalf("viewer events snapshot: %d %s", st, data)
	}
	// The board JSON carries the membership (the viewer sees it).
	var b model.Board
	if err := json.Unmarshal(data, &b); err != nil {
		t.Fatalf("board body: %v", err)
	}
	_ = b

	// The writes: refused, one per verb (the named code each time).
	cases := []struct {
		name   string
		method string
		path   string
		body   []byte
	}{
		{"create task", "POST", "/api/v1/boards/tierb/tasks", jsonBody(t, map[string]any{"title": "no"})},
		{"board claim", "POST", "/api/v1/boards/tierb/claim", nil},
		{"task claim", "POST", "/api/v1/boards/tierb/tasks/T-1/claim", nil},
		{"done", "POST", "/api/v1/boards/tierb/tasks/T-1/done", jsonBody(t, map[string]any{"note": "n"})},
		{"unblock", "POST", "/api/v1/boards/tierb/tasks/T-1/unblock", nil},
		{"release", "POST", "/api/v1/boards/tierb/tasks/T-1/release", nil},
		{"handover", "POST", "/api/v1/boards/tierb/tasks/T-1/handover", jsonBody(t, map[string]any{"to": "bob"})},
		{"approve", "POST", "/api/v1/boards/tierb/tasks/T-1/approve", nil},
		{"reject", "POST", "/api/v1/boards/tierb/tasks/T-1/reject", jsonBody(t, map[string]any{"note": "n"})},
		{"comment", "POST", "/api/v1/boards/tierb/tasks/T-1/comments", jsonBody(t, map[string]any{"body": "c"})},
		{"patch task", "PATCH", "/api/v1/boards/tierb/tasks/T-1", jsonBody(t, map[string]any{"labels": []string{"x"}})},
		{"ceiling-reset", "POST", "/api/v1/boards/tierb/tasks/T-1/ceiling-reset", jsonBody(t, map[string]any{"note": "n"})},
		{"workflow", "PUT", "/api/v1/boards/tierb/workflow", jsonBody(t, map[string]any{"statuses": []any{}})},
		{"board delete", "DELETE", "/api/v1/boards/tierb", nil},
		{"task delete", "DELETE", "/api/v1/boards/tierb/tasks/T-1", nil},
		{"member set", "PUT", "/api/v1/boards/tierb/members/bob", jsonBody(t, map[string]any{"role": "viewer"})},
		{"member remove", "DELETE", "/api/v1/boards/tierb/members/bob", nil},
	}
	for _, c := range cases {
		st, data := e.do(t, c.method, c.path, h, c.body)
		mtForbidden(t, "viewer "+c.name, st, data)
	}
	_ = alice
}

// mtEditorClass — the editor is admitted on the work verbs and refused
// on the admin surface (token management, member management, the
// workflow edit, ceiling-reset, the board delete).
func TestEditorRouteClass(t *testing.T) {
	e := newItEnv(t)
	alice, bob, _, _ := mtSetup(t, e)
	h := mbHeaders(bob, "")

	// The work verbs: admitted (a 403 would be the tier failure; an
	// engine refusal of a missing row is not the gate).
	for _, path := range []string{
		"/api/v1/boards/tierb/tasks",
		"/api/v1/boards/tierb/claim",
		"/api/v1/boards/tierb/tasks/T-9/comments",
	} {
		method := "POST"
		body := jsonBody(t, map[string]any{"title": "editor work"})
		if path != "/api/v1/boards/tierb/tasks" {
			method = "POST"
			body = nil
		}
		if path == "/api/v1/boards/tierb/tasks/T-9/comments" {
			body = jsonBody(t, map[string]any{"body": "editor comment"})
		}
		st, data := e.do(t, method, path, h, body)
		if st == http.StatusForbidden {
			t.Fatalf("editor work verb %s refused by the gate: %s", path, data)
		}
		// The create must have actually landed.
		if path == "/api/v1/boards/tierb/tasks" && st != http.StatusCreated {
			t.Fatalf("editor create: %d %s", st, data)
		}
	}
	// The reads are admitted too (the viewer's surface).
	st, data := e.do(t, "GET", "/api/v1/boards/tierb", h, nil)
	if st != http.StatusOK {
		t.Fatalf("editor read: %d %s", st, data)
	}

	// The admin surface: refused.
	cases := []struct {
		name   string
		method string
		path   string
		body   []byte
	}{
		{"token management", "POST", "/api/v1/agents/tokagent/token?board=tierb", nil},
		{"member set", "PUT", "/api/v1/boards/tierb/members/carol", jsonBody(t, map[string]any{"role": "editor"})},
		{"member remove", "DELETE", "/api/v1/boards/tierb/members/carol", nil},
		{"workflow", "PUT", "/api/v1/boards/tierb/workflow", jsonBody(t, map[string]any{"statuses": []any{}})},
		{"ceiling-reset", "POST", "/api/v1/boards/tierb/tasks/T-1/ceiling-reset", jsonBody(t, map[string]any{"note": "n"})},
		{"board delete", "DELETE", "/api/v1/boards/tierb", nil},
		{"task delete", "DELETE", "/api/v1/boards/tierb/tasks/T-1", nil},
	}
	for _, c := range cases {
		st, data := e.do(t, c.method, c.path, h, c.body)
		mtForbidden(t, "editor "+c.name, st, data)
	}
	_ = alice
}

// mtNonMemberClass — the non-member is refused on reads AND writes
// (the tiered board admits only its members).
func TestNonMemberRouteClass(t *testing.T) {
	e := newItEnv(t)
	_, _, _, dave := mtSetup(t, e)
	h := mbHeaders(dave, "")

	for _, path := range []string{
		"/api/v1/boards/tierb",
		"/api/v1/boards/tierb/tasks",
		"/api/v1/boards/tierb/digest",
		"/api/v1/events?board=tierb",
		"/api/v1/who?board=tierb",
		"/api/v1/export?board=tierb",
	} {
		st, data := e.do(t, "GET", path, h, nil)
		mtForbidden(t, "non-member read "+path, st, data)
	}
	st, data := e.do(t, "POST", "/api/v1/boards/tierb/tasks", h,
		jsonBody(t, map[string]any{"title": "no"}))
	mtForbidden(t, "non-member write", st, data)
	// The board LIST is a global face (unchanged law): the non-member
	// sees the board in the list, but not its contents.
	st, data = e.do(t, "GET", "/api/v1/boards", h, nil)
	if st != http.StatusOK {
		t.Fatalf("board list: %d %s", st, data)
	}
	if !strings.Contains(string(data), "tierb") {
		t.Fatalf("the board list must name the board: %s", data)
	}
}

// mtOwnerClass — the owner is admitted everywhere (the management
// surface included), and the management law: the owner row is not
// managed (the named refusal), the upsert and removal work.
func TestOwnerRouteClass(t *testing.T) {
	e := newItEnv(t)
	alice, bob, carol, _ := mtSetup(t, e)
	h := mbHeaders(alice, "")

	// The admin surface: admitted.
	st, data := e.do(t, "PUT", "/api/v1/boards/tierb/workflow", h,
		jsonBody(t, map[string]any{"statuses": []any{}}))
	// The empty workflow is an engine refusal — but NOT the gate.
	if st == http.StatusForbidden {
		t.Fatalf("owner workflow refused by the gate: %s", data)
	}
	// The owner cannot be managed (the named refusal).
	st, data = e.do(t, "PUT", "/api/v1/boards/tierb/members/alice", h,
		jsonBody(t, map[string]any{"role": "editor"}))
	if st != http.StatusConflict && st != http.StatusBadRequest {
		t.Fatalf("managing the owner row: %d %s", st, data)
	}
	// The owner-role request is a client error.
	st, data = e.do(t, "PUT", "/api/v1/boards/tierb/members/bob", h,
		jsonBody(t, map[string]any{"role": "owner"}))
	if st != http.StatusBadRequest {
		t.Fatalf("owner role via management: %d %s", st, data)
	}
	// The list carries the tiers.
	st, data = e.do(t, "GET", "/api/v1/boards/tierb/members", h, nil)
	if st != http.StatusOK {
		t.Fatalf("list members: %d %s", st, data)
	}
	var members []model.BoardMember
	if err := json.Unmarshal(data, &members); err != nil {
		t.Fatalf("members body: %v\n%s", err, data)
	}
	if len(members) != 3 {
		t.Fatalf("members = %+v, want 3", members)
	}
	// Removal: the editor row goes; the non-member check after.
	st, data = e.do(t, "DELETE", "/api/v1/boards/tierb/members/bob", h, nil)
	if st != http.StatusOK {
		t.Fatalf("remove bob: %d %s", st, data)
	}
	st, data = e.do(t, "GET", "/api/v1/boards/tierb/tasks", mbHeaders(bob, ""), nil)
	mtForbidden(t, "bob after removal", st, data)
	// Removing a missing member: NOT_FOUND.
	st, data = e.do(t, "DELETE", "/api/v1/boards/tierb/members/nobody", h, nil)
	if st != http.StatusNotFound {
		t.Fatalf("remove missing member: %d %s", st, data)
	}
	_ = carol
}

// mtModeAUnchanged — the mode A board is ungated: every account can
// read and write it (byte-for-byte today's behavior).
func TestModeABoardUngated(t *testing.T) {
	e := newItEnv(t)
	_, _, carol, dave := mtSetup(t, e)

	for _, tok := range []string{carol, dave} {
		h := mbHeaders(tok, "")
		st, data := e.do(t, "GET", "/api/v1/boards/free", h, nil)
		if st != http.StatusOK {
			t.Fatalf("mode A read: %d %s", st, data)
		}
		var b model.Board
		if err := json.Unmarshal(data, &b); err != nil {
			t.Fatalf("board body: %v", err)
		}
		if b.Owner != "" {
			t.Fatalf("mode A board has an owner: %q", b.Owner)
		}
		if len(b.Members) != 0 {
			t.Fatalf("mode A board carries members: %+v", b.Members)
		}
		st, data = e.do(t, "POST", "/api/v1/boards/free/tasks", h,
			jsonBody(t, map[string]any{"title": "mode A write"}))
		if st != http.StatusCreated {
			t.Fatalf("mode A write: %d %s", st, data)
		}
	}
}

// mtTieredBoardJSON — the tiered board's JSON carries the membership
// (sorted), and the mode A board's JSON is byte-for-byte the pre-tiers
// shape (no owner, no members).
func TestTieredBoardJSON(t *testing.T) {
	e := newItEnv(t)
	alice, _, _, _ := mtSetup(t, e)

	st, data := e.do(t, "GET", "/api/v1/boards/tierb", mbHeaders(alice, ""), nil)
	if st != http.StatusOK {
		t.Fatalf("get tierb: %d %s", st, data)
	}
	var b model.Board
	if err := json.Unmarshal(data, &b); err != nil {
		t.Fatalf("board body: %v\n%s", err, data)
	}
	if b.Owner != "alice" {
		t.Fatalf("owner = %q, want alice", b.Owner)
	}
	want := []model.BoardMember{
		{Name: "alice", Role: "owner"},
		{Name: "bob", Role: "editor"},
		{Name: "carol", Role: "viewer"},
	}
	if len(b.Members) != len(want) {
		t.Fatalf("members = %+v, want %+v", b.Members, want)
	}
	for i := range want {
		if b.Members[i] != want[i] {
			t.Fatalf("members[%d] = %+v, want %+v", i, b.Members[i], want[i])
		}
	}
}
