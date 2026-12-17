// SPDX-License-Identifier: AGPL-3.0-only

// crossboard_test.go — the cross-board reads (M13, LIA-347): the task
// list union (board key "*"), the mode B reachability law (an owned
// board is absent from the union and named in skipped), the per-board
// face byte-for-byte unchanged, and the merged stats view
// (stats?all=1: per-board attention arrays, combined aggregates,
// skipped named).
package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// cbBoard creates a board through the shared token and returns its key.
func cbBoard(t *testing.T, e *itEnv, key string) {
	t.Helper()
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders("setup"),
		jsonBody(t, map[string]any{"name": key, "key": key}))
	if st != http.StatusCreated {
		t.Fatalf("create board %s: %d %s", key, st, data)
	}
}

// cbReviewRow seeds one review-gate row on a named board and returns its
// key (create with a reviewer, claim as alice, submit to review).
func cbReviewRow(t *testing.T, e *itEnv, board, title string) string {
	t.Helper()
	st, data := e.do(t, "POST", "/api/v1/boards/"+board+"/tasks", itHeaders("setup"),
		jsonBody(t, map[string]any{"title": title, "reviewer": "owner"}))
	if st != http.StatusCreated {
		t.Fatalf("create task on %s: %d %s", board, st, data)
	}
	var task model.Task
	if err := json.Unmarshal(data, &task); err != nil {
		t.Fatalf("task body: %v\n%s", err, data)
	}
	if st, data := e.do(t, "PATCH", "/api/v1/boards/"+board+"/tasks/"+task.Key,
		itHeaders("setup"), jsonBody(t, map[string]any{"status": "ready", "version": task.Version})); st != http.StatusOK {
		t.Fatalf("ready %s/%s: %d %s", board, task.Key, st, data)
	}
	if st, data := e.do(t, "POST", "/api/v1/boards/"+board+"/tasks/"+task.Key+"/claim",
		itHeaders("alice"), nil); st != http.StatusOK {
		t.Fatalf("claim %s/%s: %d %s", board, task.Key, st, data)
	}
	if st, data := e.do(t, "PATCH", "/api/v1/boards/"+board+"/tasks/"+task.Key,
		itHeaders("alice"), jsonBody(t, map[string]any{"status": "review", "version": task.Version + 2})); st != http.StatusOK {
		t.Fatalf("review %s/%s: %d %s", board, task.Key, st, data)
	}
	return task.Key
}

// cbUnionPage is the wildcard response shape (TaskUnion on the wire:
// the page fields + the named skipped boards).
type cbUnionPage struct {
	Items      []model.Task `json:"items"`
	NextCursor *string      `json:"next_cursor"`
	Skipped    []string     `json:"skipped"`
}

// TestCrossBoardUnion is the acceptance core: two boards with one review
// row each, the wildcard returns both tagged with their board keys
// (board-key ascending), the per-board face is byte-for-byte unchanged,
// and no skipped field appears in mode A.
func TestCrossBoardUnion(t *testing.T) {
	e := newItEnv(t)
	cbBoard(t, e, "b1")
	cbBoard(t, e, "b2")
	k1 := cbReviewRow(t, e, "b1", "b1 review")
	k2 := cbReviewRow(t, e, "b2", "b2 review")
	// a ready row must not leak into a status-filtered union
	st, data := e.do(t, "POST", "/api/v1/boards/b1/tasks", itHeaders("setup"),
		jsonBody(t, map[string]any{"title": "b1 ready"}))
	if st != http.StatusCreated {
		t.Fatalf("create ready row: %d %s", st, data)
	}

	// The wildcard: the union, one cursor across the boards.
	st, data = e.do(t, "GET", "/api/v1/boards/*/tasks?status=review", itHeaders("bob"), nil)
	if st != http.StatusOK {
		t.Fatalf("union: %d %s", st, data)
	}
	var union cbUnionPage
	if err := json.Unmarshal(data, &union); err != nil {
		t.Fatalf("union body: %v\n%s", err, data)
	}
	if len(union.Items) != 2 {
		t.Fatalf("union rows: %d, want 2: %s", len(union.Items), data)
	}
	if union.Items[0].Board != "b1" || union.Items[0].Key != k1 ||
		union.Items[1].Board != "b2" || union.Items[1].Key != k2 {
		t.Fatalf("union order: %s/%s, %s/%s — want b1/%s, b2/%s",
			union.Items[0].Board, union.Items[0].Key, union.Items[1].Board, union.Items[1].Key, k1, k2)
	}
	if union.NextCursor != nil || union.Skipped != nil {
		t.Fatalf("union envelope: next=%v skipped=%v — want both absent (mode A)",
			*union.NextCursor, union.Skipped)
	}

	// The per-board face is byte-for-byte unchanged: the same row, and
	// the raw body carries no skipped key.
	st, data = e.do(t, "GET", "/api/v1/boards/b1/tasks?status=review", itHeaders("bob"), nil)
	if st != http.StatusOK {
		t.Fatalf("per-board list: %d %s", st, data)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("per-board raw: %v\n%s", err, data)
	}
	if _, has := raw["skipped"]; has {
		t.Fatalf("per-board body carries a skipped key: %s", data)
	}
	var page struct {
		Items []model.Task `json:"items"`
	}
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("per-board body: %v\n%s", err, data)
	}
	if len(page.Items) != 1 || page.Items[0].Key != k1 || page.Items[0].Board != "b1" {
		t.Fatalf("per-board rows: %+v, want the one b1 row", page.Items)
	}
	// the union item and the per-board item are the same task object
	bu, err := json.Marshal(union.Items[0])
	if err != nil {
		t.Fatalf("marshal union item: %v", err)
	}
	bp, err := json.Marshal(page.Items[0])
	if err != nil {
		t.Fatalf("marshal per-board item: %v", err)
	}
	if !bytes.Equal(bu, bp) {
		t.Fatalf("union item differs from the per-board item: %s vs %s", bu, bp)
	}
}

// TestCrossBoardReachability pins the mode B ownership law on the
// union: an owned board is absent from a non-owner's union and named in
// skipped, and the owner's union carries it (nothing skipped).
func TestCrossBoardReachability(t *testing.T) {
	e := newItEnv(t)
	cbBoard(t, e, "b1")
	k1 := cbReviewRow(t, e, "b1", "b1 review")

	// The admin surface mints the account; the account's board is owned
	// by it (the mode B law).
	tok := mbCreateAccount(t, e, "alice")
	st, data := e.do(t, "POST", "/api/v1/boards", mbHeaders(tok, ""),
		jsonBody(t, map[string]any{"name": "own", "key": "own"}))
	if st != http.StatusCreated {
		t.Fatalf("account creates board: %d %s", st, data)
	}
	cbReviewRow(t, e, "own", "own review")

	// A non-owner (shared token, the X-Agent identity): the owned board
	// is absent from the union and named in skipped.
	st, data = e.do(t, "GET", "/api/v1/boards/*/tasks?status=review", itHeaders("bob"), nil)
	if st != http.StatusOK {
		t.Fatalf("union (bob): %d %s", st, data)
	}
	var union cbUnionPage
	if err := json.Unmarshal(data, &union); err != nil {
		t.Fatalf("union body: %v\n%s", err, data)
	}
	if len(union.Items) != 1 || union.Items[0].Board != "b1" || union.Items[0].Key != k1 {
		t.Fatalf("bob's union: %+v, want the b1 row alone", union.Items)
	}
	if len(union.Skipped) != 1 || union.Skipped[0] != "own" {
		t.Fatalf("skipped: %v, want [own]", union.Skipped)
	}

	// The owner (the locked identity): the owned board is in, nothing
	// skipped.
	st, data = e.do(t, "GET", "/api/v1/boards/*/tasks?status=review", mbHeaders(tok, ""), nil)
	if st != http.StatusOK {
		t.Fatalf("union (alice): %d %s", st, data)
	}
	union = cbUnionPage{}
	if err := json.Unmarshal(data, &union); err != nil {
		t.Fatalf("union body: %v\n%s", err, data)
	}
	if len(union.Items) != 2 {
		t.Fatalf("alice's union: %+v, want the b1 + own rows", union.Items)
	}
	boards := map[string]bool{}
	for _, it := range union.Items {
		boards[it.Board] = true
	}
	if !boards["b1"] || !boards["own"] {
		t.Fatalf("alice's union boards: %v, want b1 + own", boards)
	}
	if union.Skipped != nil {
		t.Fatalf("skipped: %v, want absent for the owner", union.Skipped)
	}
}

// TestStatsAllMerged pins the merged stats view (stats?all=1) over the
// LIVE serve loop: the per-board attention arrays (board-key ascending,
// an empty array for a quiet board), the combined attention, and the
// combined waiting_on — with the attention mark written by the real
// sweep tick (the blocked-stale class, past the 720-minute threshold).
// The plain stats response carries no merged-view fields.
func TestStatsAllMerged(t *testing.T) {
	t0 := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	clock := &advClock{now: t0}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "cb.db")
	srv, err := api.New(api.Config{
		RateLimit: &api.RateLimit{Capacity: 1_000_000, RefillPerMin: 1_000_000,
			TokenCapacity: 1_000_000, TokenRefillPerMin: 1_000_000},
		Database:       dbPath,
		Listen:         "127.0.0.1:0",
		Token:          itToken,
		Version:        "cb",
		Agent:          "cb-agent",
		Clock:          clock,
		AttentionEvery: 150 * time.Millisecond,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	e := &itEnv{srv: srv, ts: ts}
	cbBoard(t, e, "b1")
	cbBoard(t, e, "b2")

	// One silent blocked row on b1 (the sweep's blocked-stale class);
	// b2 stays quiet.
	st, data := e.do(t, "POST", "/api/v1/boards/b1/tasks", itHeaders("setup"),
		jsonBody(t, map[string]any{"title": "b1 blocked"}))
	if st != http.StatusCreated {
		t.Fatalf("create blocked row: %d %s", st, data)
	}
	var task model.Task
	if err := json.Unmarshal(data, &task); err != nil {
		t.Fatalf("task body: %v\n%s", err, data)
	}
	st, data = e.do(t, "PATCH", "/api/v1/boards/b1/tasks/"+task.Key, itHeaders("setup"),
		jsonBody(t, map[string]any{"status": "ready", "version": task.Version}))
	if st != http.StatusOK {
		t.Fatalf("ready: %d %s", st, data)
	}
	st, data = e.do(t, "PATCH", "/api/v1/boards/b1/tasks/"+task.Key, itHeaders("setup"),
		jsonBody(t, map[string]any{"status": "blocked", "note": "needs a human", "version": task.Version + 1}))
	if st != http.StatusOK {
		t.Fatalf("block: %d %s", st, data)
	}

	// Past the 720-minute blocked-stale threshold: the next tick marks.
	clock.set(t0.Add(721 * time.Minute))
	time.Sleep(400 * time.Millisecond)

	// The merged view: per-board attention arrays + combined aggregates.
	st, data = e.do(t, "GET", "/api/v1/stats?all=1", itHeaders("bob"), nil)
	if st != http.StatusOK {
		t.Fatalf("stats all: %d %s", st, data)
	}
	var rawAll map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawAll); err != nil {
		t.Fatalf("stats all raw: %v\n%s", err, data)
	}
	var all struct {
		Attention []string           `json:"attention"`
		Boards    []model.StatsBoard `json:"boards"`
		Skipped   []string           `json:"skipped"`
		WaitingOn *model.WaitingOn   `json:"waiting_on"`
	}
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatalf("stats all body: %v\n%s", err, data)
	}
	if len(all.Boards) != 2 || all.Boards[0].Board != "b1" || all.Boards[1].Board != "b2" {
		t.Fatalf("boards rows: %+v, want b1 + b2 ascending", all.Boards)
	}
	if len(all.Boards[0].Attention) != 1 || all.Boards[0].Attention[0] != task.Key {
		t.Fatalf("b1 attention: %+v, want [%s]", all.Boards[0].Attention, task.Key)
	}
	if len(all.Boards[1].Attention) != 0 {
		t.Fatalf("b2 attention: %+v, want an EMPTY array (a quiet board still gets its row)", all.Boards[1].Attention)
	}
	if len(all.Attention) != 1 || all.Attention[0] != task.Key {
		t.Fatalf("combined attention: %v, want [%s]", all.Attention, task.Key)
	}
	if all.WaitingOn == nil || all.WaitingOn.OldestByStatus == nil {
		t.Fatalf("waiting_on absent in the merged view")
	}
	if _, has := all.WaitingOn.OldestByStatus["blocked"]; !has {
		t.Fatalf("combined waiting_on lacks the blocked class: %+v", all.WaitingOn)
	}
	if all.Skipped != nil {
		t.Fatalf("skipped: %v, want absent (mode A)", all.Skipped)
	}

	// The plain stats response carries no merged-view fields at all.
	st, data = e.do(t, "GET", "/api/v1/stats", itHeaders("bob"), nil)
	if st != http.StatusOK {
		t.Fatalf("plain stats: %d %s", st, data)
	}
	var rawPlain map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawPlain); err != nil {
		t.Fatalf("plain stats raw: %v\n%s", err, data)
	}
	if _, has := rawPlain["boards"]; has {
		t.Fatalf("plain stats carries a boards key: %s", data)
	}
	if _, has := rawPlain["skipped"]; has {
		t.Fatalf("plain stats carries a skipped key: %s", data)
	}
	_ = rawAll
}

// TestStatsBoardScoped pins the REST face of the board-scoped stats
// read: stats?board= scopes every field to the named board (the
// membership gate, the read class — the same pattern as who?board=), an
// absent selector stays the global view, an unknown board is a NOT_FOUND
// refusal, and ?board= wins over ?all=1 (the specific read over the
// merged one). The fixture's two boards carry different shapes, so a
// silently-dropped selector (the defect: the global payload regardless)
// fails every assertion.
func TestStatsBoardScoped(t *testing.T) {
	e := newItEnv(t)
	cbBoard(t, e, "b1")
	cbBoard(t, e, "b2")

	// Board b1: two ready rows. Board b2: one ready row and one blocked
	// row — the shapes differ, so a leak in either direction is visible.
	cbReadyRow := func(board, title string) {
		t.Helper()
		st, data := e.do(t, "POST", "/api/v1/boards/"+board+"/tasks", itHeaders("setup"),
			jsonBody(t, map[string]any{"title": title}))
		if st != http.StatusCreated {
			t.Fatalf("create %s row: %d %s", board, st, data)
		}
		var task model.Task
		if err := json.Unmarshal(data, &task); err != nil {
			t.Fatalf("task body: %v\n%s", err, data)
		}
		if st, data := e.do(t, "PATCH", "/api/v1/boards/"+board+"/tasks/"+task.Key,
			itHeaders("setup"), jsonBody(t, map[string]any{"status": "ready", "version": task.Version})); st != http.StatusOK {
			t.Fatalf("ready %s/%s: %d %s", board, task.Key, st, data)
		}
	}
	cbReadyRow("b1", "b1 ready 1")
	cbReadyRow("b1", "b1 ready 2")
	cbReadyRow("b2", "b2 ready")
	st, data := e.do(t, "POST", "/api/v1/boards/b2/tasks", itHeaders("setup"),
		jsonBody(t, map[string]any{"title": "b2 blocked"}))
	if st != http.StatusCreated {
		t.Fatalf("create blocked row: %d %s", st, data)
	}
	var blocked model.Task
	if err := json.Unmarshal(data, &blocked); err != nil {
		t.Fatalf("blocked task body: %v\n%s", err, data)
	}
	st, data = e.do(t, "PATCH", "/api/v1/boards/b2/tasks/"+blocked.Key, itHeaders("setup"),
		jsonBody(t, map[string]any{"status": "ready", "version": blocked.Version}))
	if st != http.StatusOK {
		t.Fatalf("blocked ready: %d %s", st, data)
	}
	st, data = e.do(t, "PATCH", "/api/v1/boards/b2/tasks/"+blocked.Key, itHeaders("setup"),
		jsonBody(t, map[string]any{"status": "blocked", "note": "waiting", "version": blocked.Version + 1}))
	if st != http.StatusOK {
		t.Fatalf("blocked: %d %s", st, data)
	}

	statsOf := func(query, agent string) model.Stats {
		t.Helper()
		st, data := e.do(t, "GET", "/api/v1/stats"+query, itHeaders(agent), nil)
		if st != http.StatusOK {
			t.Fatalf("stats%s: %d %s", query, st, data)
		}
		var out model.Stats
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("stats%s body: %v\n%s", query, err, data)
		}
		return out
	}

	// Absent selector: the global view across all boards (unchanged).
	if g := statsOf("", "bob"); g.ByStatus["ready"] != 3 || g.ByStatus["blocked"] != 1 {
		t.Fatalf("global by_status: %+v, want ready=3 blocked=1", g.ByStatus)
	}
	// board=b1: scoped to b1 — b2's rows must not appear.
	if b1 := statsOf("?board=b1", "bob"); b1.ByStatus["ready"] != 2 || b1.ByStatus["blocked"] != 0 {
		t.Fatalf("b1 by_status: %+v, want ready=2 blocked=0", b1.ByStatus)
	}
	// board=b2: scoped to b2 — b1's rows must not appear, and the
	// blocked_oldest is b2's row.
	b2 := statsOf("?board=b2", "bob")
	if b2.ByStatus["ready"] != 1 || b2.ByStatus["blocked"] != 1 {
		t.Fatalf("b2 by_status: %+v, want ready=1 blocked=1", b2.ByStatus)
	}
	if b2.BlockedOldest == nil || b2.BlockedOldest.Key != blocked.Key {
		t.Fatalf("b2 blocked_oldest: %+v, want %s", b2.BlockedOldest, blocked.Key)
	}
	// board= wins over all=1: the specific read, not the merged view.
	mixed := statsOf("?board=b1&all=1", "bob")
	if mixed.ByStatus["ready"] != 2 || mixed.ByStatus["blocked"] != 0 {
		t.Fatalf("board+all by_status: %+v, want the b1-scoped payload", mixed.ByStatus)
	}
	if mixed.Boards != nil {
		t.Fatalf("board+all carries merged-view boards: %+v", mixed.Boards)
	}
	// Unknown board: a NOT_FOUND refusal, never a silent global payload.
	st, data = e.do(t, "GET", "/api/v1/stats?board=nope", itHeaders("bob"), nil)
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)
}
