// SPDX-License-Identifier: AGPL-3.0-only

// whoboard_test.go — the board-scoped roster on the wire (M11, LIA-129):
// `GET /api/v1/who?board=` scopes the roster to one board (the agents that
// have touched it; unknown board = the NOT_FOUND envelope), the global
// roster is unchanged without the selector, and the two service faces
// (local Core, remote client) read the same board-scoped roster.
package api_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/service"
	"github.com/Greg-GB/liaisely/internal/store"
)

// wbNames returns the roster's agent names in order.
func wbNames(t *testing.T, data []byte) []string {
	t.Helper()
	var page model.WhoPage
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("decode who page: %v", err)
	}
	out := make([]string, 0, len(page.Items))
	for _, a := range page.Items {
		out = append(out, a.Name)
	}
	return out
}

func wbHas(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// TestWhoBoardSurface — the REST selector: a board's roster lists only the
// agents that touched that board; the global roster is unchanged without
// the selector; an unknown board is the NOT_FOUND envelope.
func TestWhoBoardSurface(t *testing.T) {
	e := newItEnv(t)

	// Two boards; each gets one agent's first request (a create stamps the
	// per-board touch through the auth middleware).
	for _, name := range []string{"wa", "wb"} {
		st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
			[]byte(`{"name": "`+name+`"}`))
		if st != http.StatusCreated {
			t.Fatalf("create %s: %d %s", name, st, data)
		}
	}
	st, data := e.do(t, "POST", "/api/v1/boards/wa/tasks", itHeaders("alice"),
		[]byte(`{"title": "a task"}`))
	if st != http.StatusCreated {
		t.Fatalf("alice task: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/wb/tasks", itHeaders("bob"),
		[]byte(`{"title": "b task"}`))
	if st != http.StatusCreated {
		t.Fatalf("bob task: %d %s", st, data)
	}

	// wa's roster: alice is in, bob is not (he never touched wa).
	st, data = e.do(t, "GET", "/api/v1/who?board=wa", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("who wa: %d %s", st, data)
	}
	wa := wbNames(t, data)
	if !wbHas(wa, "alice") {
		t.Fatalf("wa roster missing alice (it touched wa): %v", wa)
	}
	if wbHas(wa, "bob") {
		t.Fatalf("wa roster contains bob (never touched wa) — cross-board bleed: %v", wa)
	}

	// wb's roster: bob is in, alice is not.
	st, data = e.do(t, "GET", "/api/v1/who?board=wb", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("who wb: %d %s", st, data)
	}
	wb := wbNames(t, data)
	if !wbHas(wb, "bob") {
		t.Fatalf("wb roster missing bob: %v", wb)
	}
	if wbHas(wb, "alice") {
		t.Fatalf("wb roster contains alice — cross-board bleed: %v", wb)
	}

	// The global roster (no selector) is unchanged: both agents, with the
	// global last_seen as before.
	st, data = e.do(t, "GET", "/api/v1/who", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("who global: %d %s", st, data)
	}
	g := wbNames(t, data)
	if !wbHas(g, "alice") || !wbHas(g, "bob") {
		t.Fatalf("global roster = %v, want both agents", g)
	}

	// Unknown board: the canonical NOT_FOUND envelope (a roster for a board
	// that does not exist is a client error, not an empty list).
	st, data = e.do(t, "GET", "/api/v1/who?board=nope", itHeaders(itAgent), nil)
	if st != http.StatusNotFound {
		t.Fatalf("who nope: %d %s, want 404", st, data)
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

// TestWhoStaleReading — the aging reading on the wire (roster hygiene):
// a roster row with no touch in the 30-day default reads `stale` in
// who?board=, sitting next to a recently-silent row that reads `dead`
// (the two readings are distinct — old is not merely quiet), and a row
// past the board's own 1-day window reads stale too (the per-board
// override is live on the read path; no row is deleted for it).
func TestWhoStaleReading(t *testing.T) {
	e := newItEnv(t)

	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		[]byte(`{"name": "stale"}`))
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}
	// Two agents touch the board (a create stamps the per-board touch
	// through the auth middleware).
	st, data = e.do(t, "POST", "/api/v1/boards/stale/tasks", itHeaders("ancient"),
		[]byte(`{"title": "one"}`))
	if st != http.StatusCreated {
		t.Fatalf("ancient task: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/stale/tasks", itHeaders("quiet"),
		[]byte(`{"title": "two"}`))
	if st != http.StatusCreated {
		t.Fatalf("quiet task: %d %s", st, data)
	}

	// Age the rows in the raw store: one past the 30-day default,
	// one past only the 5-minute liveness window.
	raw, err := store.Open(e.dbPath)
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	defer raw.Close()
	now := time.Now().UTC()
	ancient := now.Add(-40 * 24 * time.Hour)
	quiet := now.Add(-3 * 24 * time.Hour)
	for name, ts := range map[string]time.Time{"ancient": ancient, "quiet": quiet} {
		if err := store.UpsertAgent(context.Background(), raw, name, "", 0, ts); err != nil {
			t.Fatalf("age %s: %v", name, err)
		}
		if err := store.TouchAgentBoard(context.Background(), raw, "stale", name, ts); err != nil {
			t.Fatalf("age %s touch: %v", name, err)
		}
	}

	// The wire readout: stale sits next to dead (default window).
	st, data = e.do(t, "GET", "/api/v1/who?board=stale", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("who stale: %d %s", st, data)
	}
	var page model.WhoPage
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("decode who page: %v", err)
	}
	states := map[string]string{}
	for _, a := range page.Items {
		states[a.Name] = a.State
	}
	if states["ancient"] != "stale" {
		t.Fatalf("ancient: state = %q, want stale (40 days of silence)", states["ancient"])
	}
	if states["quiet"] != "dead" {
		t.Fatalf("quiet: state = %q, want dead (3 days — not stale)", states["quiet"])
	}

	// The board's own 1-day window: the 3-day-old row ages into stale
	// too, read live (the operator set it through the route).
	st, data = e.do(t, "PUT", "/api/v1/boards/stale/stale-window", itHeaders(itAgent),
		[]byte(`{"seconds": 86400}`))
	if st != http.StatusOK {
		t.Fatalf("set stale window: %d %s", st, data)
	}
	st, data = e.do(t, "GET", "/api/v1/who?board=stale", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("who stale (override): %d %s", st, data)
	}
	page = model.WhoPage{}
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("decode who page: %v", err)
	}
	states = map[string]string{}
	for _, a := range page.Items {
		states[a.Name] = a.State
	}
	if states["ancient"] != "stale" || states["quiet"] != "stale" {
		t.Fatalf("1-day window: states = %v, want both stale", states)
	}
}

// TestWhoBoardParity — the two service faces read the same board-scoped
// roster: a touch through the remote face is visible on both the remote
// WhoBoard and the in the local Core (touch → read, I-catalog shape).
func TestWhoBoardParity(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "parity.db")
	srv, err := api.New(api.Config{
		Database: dbPath,
		Listen:   "127.0.0.1:0",
		Token:    itToken,
		Version:  "it",
		Agent:    itAgent,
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
	ctx := context.Background()

	localDB, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open local handle: %v", err)
	}
	t.Cleanup(func() { localDB.Close() })
	local := service.NewCore(logic.New(localDB))
	remote := api.NewRemote(ts.URL, itToken, itAgent)

	board, err := remote.CreateBoard(ctx, model.BoardSpec{
		Key: "wp", Name: "Parity", Prefix: "WP", Workflow: model.W1Default,
	}, itAgent)
	if err != nil {
		t.Fatalf("create board: %v", err)
	}
	// carol touches the board through the remote face (the first request is
	// the membership).
	if _, err := remote.CreateTask(ctx, board.Key, model.TaskSpec{Title: "carol's task"}, "carol"); err != nil {
		t.Fatalf("carol task: %v", err)
	}

	rAgents, err := remote.WhoBoard(ctx, board.Key)
	if err != nil {
		t.Fatalf("remote who: %v", err)
	}
	lAgents, err := local.WhoBoard(ctx, board.Key)
	if err != nil {
		t.Fatalf("local who: %v", err)
	}
	rNames := make([]string, 0, len(rAgents))
	for _, a := range rAgents {
		rNames = append(rNames, a.Name)
	}
	lNames := make([]string, 0, len(lAgents))
	for _, a := range lAgents {
		lNames = append(lNames, a.Name)
	}
	// Same membership on both faces (order may differ by touch time).
	sortNames := func(ns []string) []string {
		out := append([]string(nil), ns...)
		for i := range out {
			for j := i + 1; j < len(out); j++ {
				if out[j] < out[i] {
					out[i], out[j] = out[j], out[i]
				}
			}
		}
		return out
	}
	if !reflect.DeepEqual(sortNames(rNames), sortNames(lNames)) {
		t.Fatalf("faces disagree: remote=%v local=%v", rNames, lNames)
	}
	if !wbHas(rNames, "carol") {
		t.Fatalf("remote roster missing carol: %v", rNames)
	}
	for _, a := range rAgents {
		if a.Name == "carol" && !a.Alive {
			t.Fatalf("a fresh touch must be alive on both faces: %+v", a)
		}
	}

	// Unknown board: both faces refuse with NOT_FOUND.
	if _, err := remote.WhoBoard(ctx, "nope"); err == nil {
		t.Fatal("remote who nope: expected an error")
	} else if e2, ok := model.As(err); !ok || e2.Code != model.CodeNotFound {
		t.Fatalf("remote who nope: err = %v, want NOT_FOUND", err)
	}
	if _, err := local.WhoBoard(ctx, "nope"); err == nil {
		t.Fatal("local who nope: expected an error")
	} else if e2, ok := model.As(err); !ok || e2.Code != model.CodeNotFound {
		t.Fatalf("local who nope: err = %v, want NOT_FOUND", err)
	}
}

// TestWhoCarriesBuildIdentity pins LIA-181: /api/v1/who carries the
// server's build identity (`server`), and the value is the same value
// /healthz reports as `version` — the probe a running MCP session uses
// to detect a mid-session upgrade (its cached catalog predates the
// server).
func TestWhoCarriesBuildIdentity(t *testing.T) {
	e := newItEnv(t)

	status, body := e.do(t, "GET", "/healthz", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /healthz: %d: %s", status, body)
	}
	var health struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(body, &health); err != nil || health.Version != "it" {
		t.Fatalf("healthz: %v: %s", err, body)
	}

	status, body = e.do(t, "GET", "/api/v1/who", itHeaders(itAgent), nil)
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/who: %d: %s", status, body)
	}
	var page model.WhoPage
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("who: %v: %s", err, body)
	}
	if page.Server != health.Version {
		t.Fatalf("who: server %q != healthz version %q", page.Server, health.Version)
	}
}

// TestSearchSurface — the search route (LIA-249): both faces read the
// same ranked page; empty q and unknown board are empty pages.
func TestSearchSurface(t *testing.T) {
	e := newItEnv(t)
	ctx := context.Background()
	remote := api.NewRemote(e.ts.URL, itToken, itAgent)

	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		[]byte(`{"name": "Search"}`))
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}
	const bkey = "search"
	for _, title := range []string{"needle", "needle needle needle needle needle"} {
		st, data := e.do(t, "POST", "/api/v1/boards/"+bkey+"/tasks", itHeaders(itAgent),
			[]byte(`{"title": "`+title+`"}`))
		if st != http.StatusCreated {
			t.Fatalf("create %q: %d %s", title, st, data)
		}
	}

	// The ranked page: both matches, the 5x-term task first.
	st, data = e.do(t, "GET", "/api/v1/boards/"+bkey+"/tasks/search?q=needle", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("search: %d %s", st, data)
	}
	var page model.Page[model.Task]
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("decode page: %v\n%s", err, data)
	}
	if len(page.Items) != 2 || page.Items[0].Title != "needle needle needle needle needle" {
		t.Fatalf("rank: %d items, first = %q, want 2 with the 5x-needle task first",
			len(page.Items), page.Items[0].Title)
	}
	if page.NextCursor != nil {
		t.Fatalf("small fixture: next = %v, want nil", *page.NextCursor)
	}
	// The remote client face reads the same page.
	rPage, err := remote.SearchTasks(ctx, bkey, "needle", 0, 0)
	if err != nil {
		t.Fatalf("remote search: %v", err)
	}
	if len(rPage.Items) != 2 || rPage.Items[0].Key != page.Items[0].Key {
		t.Fatalf("remote face: %d items, first = %q — must match the REST page",
			len(rPage.Items), rPage.Items[0].Key)
	}
	// Empty q: an empty page, 200 (the documented law).
	st, data = e.do(t, "GET", "/api/v1/boards/"+bkey+"/tasks/search?q=", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("empty q: %d %s", st, data)
	}
	var empty model.Page[model.Task]
	if err := json.Unmarshal(data, &empty); err != nil {
		t.Fatalf("decode empty page: %v\n%s", err, data)
	}
	if len(empty.Items) != 0 {
		t.Fatalf("empty q: %d items, want 0", len(empty.Items))
	}
	if rPage, err := remote.SearchTasks(ctx, bkey, "", 0, 0); err != nil {
		t.Fatalf("remote empty q: %v", err)
	} else if len(rPage.Items) != 0 {
		t.Fatalf("remote empty q: %d items, want 0", len(rPage.Items))
	}
	// A bad page param is a 400, like the sibling list route.
	st, data = e.do(t, "GET", "/api/v1/boards/"+bkey+"/tasks/search?q=needle&limit=abc", itHeaders(itAgent), nil)
	if st != http.StatusBadRequest {
		t.Fatalf("bad limit: %d %s, want 400", st, data)
	}
	// Unknown board: an empty page, not an error (the listTasks precedent).
	st, data = e.do(t, "GET", "/api/v1/boards/nope/tasks/search?q=needle", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("unknown board: %d %s, want 200 and an empty page", st, data)
	}
	var nope model.Page[model.Task]
	if err := json.Unmarshal(data, &nope); err != nil {
		t.Fatalf("decode: %v\n%s", err, data)
	}
	if len(nope.Items) != 0 {
		t.Fatalf("unknown board: %d items, want 0", len(nope.Items))
	}
}
