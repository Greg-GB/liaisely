// SPDX-License-Identifier: AGPL-3.0-only

// engagement_e2e_test.go — the held-channel delivery's end-to-end
// acceptance (docs/dispatcher-engagement.md Ch 1+3, LIA-755):
//
//	event → decision → delivery to a held long-poll (the batch arrives
//	on the connection) → kill the connection → not-reached event →
//	owner-queue mark → restart the connection → re-armed
//
// Over real HTTP (httptest) against a live server on a fresh
// database: the long-poll's life is the channel's life (the REST
// seam's register-on-entry / clear-on-return), the mention and the
// review move are the decisions (named targets, rule 3 / rule 2), and
// the attention tick (the shortened test hook) is the mark's writer.
package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

const engToken = "eng-e2e-token"

// engEnv is a live server with a shortened attention tick (the
// mark's writer) on a fresh database.
type engEnv struct {
	ts     *httptest.Server
	dbPath string
}

func newEngEnv(t *testing.T) *engEnv {
	t.Helper()
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	clock := &advClock{now: t0}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "eng.db")
	srv, err := api.New(api.Config{
		// The limiters are always on (M12); the e2e drives many
		// requests from one IP and one token — capacities go large,
		// like the other integration suites.
		RateLimit: &api.RateLimit{Capacity: 1_000_000, RefillPerMin: 1_000_000,
			TokenCapacity: 1_000_000, TokenRefillPerMin: 1_000_000},
		Database:       dbPath,
		Listen:         "127.0.0.1:0", // not dialed: Handler() is served by httptest
		Token:          engToken,
		Version:        "eng",
		Agent:          "noisy",
		Clock:          clock,
		AttentionEvery: 100 * time.Millisecond,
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
	return &engEnv{ts: ts, dbPath: dbPath}
}

// engDo performs one raw HTTP call as the named agent ("" omits the
// identity), returning the status and body.
func (e *engEnv) engDo(t *testing.T, method, path, agent string, body []byte) (int, []byte) {
	return e.engDoCtx(t, context.Background(), method, path, agent, body)
}

// engDoCtx is engDo on a caller context (the long-poll's kill is a
// context cancel).
func (e *engEnv) engDoCtx(t *testing.T, ctx context.Context, method, path, agent string, body []byte) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+engToken)
	if agent != "" {
		req.Header.Set("X-Agent", agent)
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
		t.Fatalf("read body: %v", err)
	}
	return res.StatusCode, data
}

func engBody(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// boardMaxSeq is the board's current last event seq (the long-polls'
// since cursors).
func (e *engEnv) boardMaxSeq(t *testing.T, db *store.DB, board string) int64 {
	t.Helper()
	var seq int64
	if err := db.QueryRowContext(context.Background(),
		"SELECT COALESCE(MAX(seq), 0) FROM events WHERE board = ?", board).Scan(&seq); err != nil {
		t.Fatalf("max seq: %v", err)
	}
	return seq
}

// TestEngagementE2EHeldChannel — the acceptance chain, end to end:
// the decision (a mention; then a review move) names "watcher"; a held
// long-poll for "watcher" is the reachability proof, so the first wake
// delivers (the batch arrives on the connection); the connection dies;
// the next wake writes the first-class not-reached; the attention tick
// marks the row for the owner's queue; the connection restarts and the
// next wake delivers again — the mark clears, the system re-armed.
func TestEngagementE2EHeldChannel(t *testing.T) {
	e := newEngEnv(t)
	db, err := store.Open(e.dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// --- setup: the board, the row, the two agents --------------------
	st, data := e.engDo(t, "POST", "/api/v1/boards", "noisy",
		engBody(t, map[string]any{"name": "Engagement E2E"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	st, data = e.engDo(t, "POST", "/api/v1/boards/"+board.Key+"/tasks", "noisy",
		engBody(t, map[string]any{"title": "the e2e row"}))
	var task model.Task
	if st != http.StatusCreated || json.Unmarshal(data, &task) != nil {
		t.Fatalf("create task: %d %s", st, data)
	}
	// The row enters the pool. The move-to-ready's fallback names a
	// live agent; no one is long-polling yet, so the outcome is a
	// not-reached — harmless: the claim below makes it not the row's
	// latest event, and no mark can stand on a superseded record.
	st, data = e.engDo(t, "PATCH", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key, "noisy",
		engBody(t, map[string]any{"version": task.Version, "status": "ready"}))
	if st != http.StatusOK || json.Unmarshal(data, &task) != nil {
		t.Fatalf("move ready: %d %s", st, data)
	}
	// "noisy" holds the row (the claim returns the ClaimResult
	// wrapper — the task under "task").
	var claimRes model.ClaimResult
	st, data = e.engDo(t, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key+"/claim", "noisy", nil)
	if st != http.StatusOK || json.Unmarshal(data, &claimRes) != nil || claimRes.Task == nil {
		t.Fatalf("claim: %d %s", st, data)
	}
	task = *claimRes.Task
	// "watcher" is the named reviewer (the no-self-review law: a
	// different agent than the holder). The patch-time reviewer law:
	// the named reviewer must carry the reviewer role — the admin
	// surface registers it (the shared token: this env runs one
	// credential, X-Agent names the acting identity).
	st, data = e.engDo(t, "PATCH", "/api/v1/agents/watcher", "noisy",
		engBody(t, map[string]any{"roles": []string{"reviewer"}}))
	if st != http.StatusOK {
		t.Fatalf("register watcher roles: %d %s", st, data)
	}
	st, data = e.engDo(t, "PATCH", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key, "noisy",
		engBody(t, map[string]any{"version": task.Version, "reviewer": "watcher"}))
	if st != http.StatusOK || json.Unmarshal(data, &task) != nil {
		t.Fatalf("patch reviewer: %d %s", st, data)
	}

	type wake struct {
		st   int
		data []byte
	}

	// --- 1. delivery to a held long-poll ------------------------------
	// "watcher" opens the long-poll (the REST seam registers the
	// channel on entry); "noisy" mentions it. The batch arrives on the
	// connection: the wake carries the mentioned event AND the
	// delivered ack.
	waitCtx, cancelWait := context.WithCancel(ctx)
	defer cancelWait()
	since := e.boardMaxSeq(t, db, board.Key)
	resCh := make(chan wake, 1)
	go func() {
		st, data := e.engDoCtx(t, waitCtx, "GET",
			"/api/v1/events?board="+board.Key+"&since="+fmt.Sprint(since)+"&timeout=10", "watcher", nil)
		resCh <- wake{st, data}
	}()
	time.Sleep(200 * time.Millisecond) // let the poll attach (the channel is registered)
	st, data = e.engDo(t, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key+"/comments", "noisy",
		engBody(t, map[string]any{"body": "@watcher batch inbound", "at": "watcher"}))
	if st != http.StatusCreated {
		t.Fatalf("mention: %d %s", st, data)
	}
	w := <-resCh // the batch arrives on the connection
	if w.st != http.StatusOK {
		t.Fatalf("woken long-poll: %d %s", w.st, w.data)
	}
	var page model.EventsPage
	if json.Unmarshal(w.data, &page) != nil {
		t.Fatalf("woken page is not JSON: %s", w.data)
	}
	var mentioned, delivered bool
	for _, ev := range page.Items {
		m, _ := ev.Data.(map[string]any)
		if ev.Kind == model.EventMentioned {
			if at, _ := m["at"].(string); at == "watcher" {
				mentioned = true
			}
		}
		if ev.Kind == model.EventDelivered {
			if tgt, _ := m["target"].(string); tgt == "watcher" {
				delivered = true
			}
		}
	}
	if !mentioned || !delivered {
		t.Fatalf("the batch on the connection: mentioned=%v delivered=%v, want both: %+v", mentioned, delivered, page.Items)
	}

	// --- 2. kill the connection ---------------------------------------
	// A second long-poll attaches, then the connection dies mid-wait
	// (the kill path: the seam's clear-on-return runs on the dead
	// connection). The goroutine is self-contained: the context
	// cancel IS the expected "error" here, so no fatal on it.
	killCtx, cancelKill := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		req, err := http.NewRequestWithContext(killCtx, http.MethodGet,
			e.ts.URL+"/api/v1/events?board="+board.Key+"&since="+fmt.Sprint(e.boardMaxSeq(t, db, board.Key))+"&timeout=10", nil)
		if err != nil {
			return
		}
		req.Header.Set("Authorization", "Bearer "+engToken)
		req.Header.Set("X-Agent", "watcher")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return // the cancel: the connection is dead
		}
		res.Body.Close()
	}()
	time.Sleep(200 * time.Millisecond) // let the poll attach
	cancelKill()                       // the connection dies
	<-doneCh                           // the seam has returned: the channel is cleared

	// --- 3. not-reached (the connection is dead) ----------------------
	// The review move names "watcher" (rule 2); no held channel: the
	// outcome is the first-class not-reached, written beside the move.
	st, data = e.engDo(t, "PATCH", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key, "noisy",
		engBody(t, map[string]any{"version": task.Version, "status": "review"}))
	if st != http.StatusOK || json.Unmarshal(data, &task) != nil {
		t.Fatalf("move to review: %d %s", st, data)
	}
	var movedSeq int64
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		if err := db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM events WHERE board = ? AND kind = 'not-reached'
			  AND json_extract(data_json, '$.target') = 'watcher'`, board.Key).Scan(&n); err != nil {
			t.Fatalf("query not-reached: %v", err)
		}
		if n > 0 {
			if err := db.QueryRowContext(ctx,
				`SELECT json_extract(data_json, '$.source') FROM events WHERE board = ? AND kind = 'not-reached'
				  AND json_extract(data_json, '$.target') = 'watcher' ORDER BY seq DESC LIMIT 1`,
				board.Key).Scan(&movedSeq); err != nil {
				t.Fatalf("not-reached source: %v", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no not-reached record for the review move within 5s")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if movedSeq == 0 {
		t.Fatal("the not-reached record carries no source seq")
	}

	// --- 4. the owner-queue mark --------------------------------------
	// The attention tick (100ms) reads the row's latest engagement
	// (the not-reached), sees it is also the row's latest event, aimed
	// at a registered agent, from a board-shaped source: it marks the
	// row.
	deadline = time.Now().Add(5 * time.Second)
	for {
		row, err := store.GetTaskByBoardKey(ctx, db, board.Key, task.Key)
		if err == nil && row != nil && row.AttentionReason != nil {
			if !strings.HasPrefix(*row.AttentionReason, "not-reached: wake to watcher undelivered since ") {
				t.Fatalf("mark class = %q, want the not-reached class", *row.AttentionReason)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no not-reached mark within 5s (row=%+v err=%v)", row, err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// --- 5. restart the connection → re-armed -------------------------
	// "watcher" opens a new long-poll (the channel is back); the next
	// mention lands: the batch arrives on the connection again, and the
	// delivered ack supersedes the record — the mark clears.
	reCtx, cancelRe := context.WithCancel(ctx)
	defer cancelRe()
	since = e.boardMaxSeq(t, db, board.Key)
	resCh = make(chan wake, 1)
	go func() {
		st, data := e.engDoCtx(t, reCtx, "GET",
			"/api/v1/events?board="+board.Key+"&since="+fmt.Sprint(since)+"&timeout=10", "watcher", nil)
		resCh <- wake{st, data}
	}()
	time.Sleep(200 * time.Millisecond) // let the poll attach
	st, data = e.engDo(t, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key+"/comments", "noisy",
		engBody(t, map[string]any{"body": "@watcher re-armed", "at": "watcher"}))
	if st != http.StatusCreated {
		t.Fatalf("re-arm mention: %d %s", st, data)
	}
	w = <-resCh // the batch arrives on the restarted connection
	if w.st != http.StatusOK {
		t.Fatalf("re-armed wake: %d %s", w.st, w.data)
	}
	page = model.EventsPage{}
	if json.Unmarshal(w.data, &page) != nil {
		t.Fatalf("re-armed page is not JSON: %s", w.data)
	}
	delivered = false
	for _, ev := range page.Items {
		m, _ := ev.Data.(map[string]any)
		if ev.Kind == model.EventDelivered {
			if tgt, _ := m["target"].(string); tgt == "watcher" {
				delivered = true
			}
		}
	}
	if !delivered {
		t.Fatalf("the re-armed batch carries no delivered ack: %+v", page.Items)
	}
	cancelRe() // the request already returned; the cancel is the belt

	// The mark clears: the row's latest delivery outcome is a
	// delivered ack (and a later event supersedes the record).
	deadline = time.Now().Add(5 * time.Second)
	for {
		row, err := store.GetTaskByBoardKey(ctx, db, board.Key, task.Key)
		if err == nil && row != nil && row.AttentionReason == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("mark did not clear after the re-armed delivery (row=%+v err=%v)", row, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
