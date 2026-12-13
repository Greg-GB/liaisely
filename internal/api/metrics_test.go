// SPDX-License-Identifier: AGPL-3.0-only

// metrics_test.go — plan M7 §4.3 (D2): the per-agent metric surface on
// GET /metrics, exercised end-to-end over real HTTP against a live server
// on a fresh database:
//
//   - the Observer counters carry the agent label (claims by the claimer,
//     transitions by the actor — the reaper as "board", mentions by the
//     MENTIONED agent)
//   - the per-scrape gauges: done tasks credited to the completing agent
//     (end role + updated_by) and the oldest review age per reviewing agent
//
// The scenario (board "mb", W2 review-gated):
//
//	T1 (reviewer opencode): opencode backlog→ready, hermes claims
//	    (ready→in_progress), hermes in_progress→review, hermes comments
//	    "@opencode", opencode approves (review→done)
//	T2 (reviewer opencode): opencode backlog→ready, hermes claims,
//	    hermes in_progress→review — left in review for the age gauge
//
// Expected after the scenario:
//
//	lia_claims_total{agent="hermes"}                            2
//	lia_transitions_total{agent="opencode",from="backlog",to="ready"}    2
//	lia_transitions_total{agent="hermes",from="ready",to="in_progress"}  2
//	lia_transitions_total{agent="hermes",from="in_progress",to="review"} 2
//	lia_transitions_total{agent="opencode",from="review",to="done"}      1
//	lia_mentions_total{agent="opencode"}                          1
//	lia_tasks_done_by_agent{board="mb",agent="opencode"}          1
//	lia_review_age_seconds{board="mb",agent="opencode"}          >= 0
package api_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/ghpoll"
	"github.com/Greg-GB/liaisely/internal/model"
)

// parseProm parses Prometheus text into a map "name{labels}" → value
// (comment lines skipped). Enough for these tests: no escaping is in play.
func parseProm(t *testing.T, body string) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	for _, line := range strings.Split(body, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.LastIndex(line, " ")
		if i < 0 {
			t.Fatalf("unparsable metric line: %q", line)
		}
		v, err := strconv.ParseFloat(line[i+1:], 64)
		if err != nil {
			t.Fatalf("unparsable value in %q: %v", line, err)
		}
		if _, dup := out[line[:i]]; dup {
			t.Fatalf("duplicate series line: %q", line)
		}
		out[line[:i]] = v
	}
	return out
}

func TestMetricsPerAgent(t *testing.T) {
	e := newItEnv(t)

	// Board "mb" on the review-gated workflow.
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "Metrics Board", "key": "mb", "workflow": model.W2ReviewGated}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	if board.Key != "mb" {
		t.Fatalf("board key: %+v", board)
	}

	// --- scenario helpers ----------------------------------------------------
	create := func(title, reviewer string) model.Task {
		var tk model.Task
		st, data := e.do(t, "POST", "/api/v1/boards/mb/tasks", itHeaders("cli"),
			jsonBody(t, map[string]any{"title": title, "reviewer": reviewer}))
		if st != http.StatusCreated || json.Unmarshal(data, &tk) != nil {
			t.Fatalf("create %s: %d %s", title, st, data)
		}
		return tk
	}
	move := func(tk model.Task, actor, to string) model.Task {
		st, data := e.do(t, "PATCH", "/api/v1/boards/mb/tasks/"+tk.Key, itHeaders(actor),
			jsonBody(t, map[string]any{"version": tk.Version, "status": to}))
		if st != http.StatusOK || json.Unmarshal(data, &tk) != nil {
			t.Fatalf("move %s to %s as %s: %d %s", tk.Key, to, actor, st, data)
		}
		return tk
	}
	claim := func(tk model.Task, actor string) model.Task {
		var cr model.ClaimResult
		st, data := e.do(t, "POST", "/api/v1/boards/mb/tasks/"+tk.Key+"/claim", itHeaders(actor), nil)
		if st != http.StatusOK || json.Unmarshal(data, &cr) != nil || cr.Task == nil {
			t.Fatalf("claim %s as %s: %d %s", tk.Key, actor, st, data)
		}
		return *cr.Task
	}

	// --- T1: the full path to done ------------------------------------------
	t1 := create("T1", "opencode")
	t1 = move(t1, "opencode", "ready")
	t1 = claim(t1, "hermes")
	t1 = move(t1, "hermes", "review")
	st, data = e.do(t, "POST", "/api/v1/boards/mb/tasks/"+t1.Key+"/comments", itHeaders("hermes"),
		jsonBody(t, map[string]any{"body": "please review", "at": "opencode"}))
	if st != http.StatusCreated {
		t.Fatalf("mention comment: %d %s", st, data)
	}
	st, data = e.do(t, "POST", "/api/v1/boards/mb/tasks/"+t1.Key+"/approve", itHeaders("opencode"),
		jsonBody(t, map[string]any{"note": "ok"}))
	if st != http.StatusOK || json.Unmarshal(data, &t1) != nil || t1.Status != "done" {
		t.Fatalf("approve T1: %d %s", st, data)
	}

	// --- T2: left in review (the age gauge) ----------------------------------
	t2 := create("T2", "opencode")
	t2 = move(t2, "opencode", "ready")
	t2 = claim(t2, "hermes")
	t2 = move(t2, "hermes", "review")

	// --- the scrape ----------------------------------------------------------
	// The scrape carries the board token (the ops surface is
	// token-gated, M12, LIA-164) and no agent (a read).
	st, data = e.do(t, "GET", "/metrics", itHeaders(""), nil)
	if st != http.StatusOK {
		t.Fatalf("metrics: %d", st)
	}
	m := parseProm(t, string(data))

	assertExact := func(series string, want float64) {
		t.Helper()
		got, ok := m[series]
		if !ok || got != want {
			t.Fatalf("%s = %v (present=%v), want %v", series, got, ok, want)
		}
	}
	assertExact(`lia_claims_total{agent="hermes"}`, 2)
	if _, ok := m[`lia_claims_total{agent="opencode"}`]; ok {
		t.Fatalf("opencode must have no claims: %v", m[`lia_claims_total{agent="opencode"}`])
	}
	assertExact(`lia_transitions_total{agent="opencode",from="backlog",to="ready"}`, 2)
	assertExact(`lia_transitions_total{agent="hermes",from="ready",to="in_progress"}`, 2)
	assertExact(`lia_transitions_total{agent="hermes",from="in_progress",to="review"}`, 2)
	assertExact(`lia_transitions_total{agent="opencode",from="review",to="done"}`, 1)
	// opencode was mentioned three times: the one comment @-mention on T1
	// plus the two review-entry wakes (LIA-697: a review assignment is a
	// mention — T1's and T2's moves into review each wake the reviewer).
	assertExact(`lia_mentions_total{agent="opencode"}`, 3)
	// Per-scrape gauges (labels render sorted: agent before board).
	assertExact(`lia_tasks_done_by_agent{agent="opencode",board="mb"}`, 1)
	age, ok := m[`lia_review_age_seconds{agent="opencode",board="mb"}`]
	if !ok || age < 0 {
		t.Fatalf("lia_review_age_seconds{agent=opencode,board=mb} = %v (present=%v), want >= 0", age, ok)
	}
	// The pre-existing board-level gauge is untouched.
	assertExact(`lia_tasks_by_status{board="mb",status="review"}`, 1)
}

// TestMetricsLongpollWaiters — the waiter presence gauge (G4,
// LIA-263): one attached long-poll reader counts as exactly 1, and
// the counter returns to 0 when the reader leaves. A since past the
// end finds nothing new, so the handler blocks until its 2s timeout
// — the attachment window the gauge must span.
func TestMetricsLongpollWaiters(t *testing.T) {
	e := newItEnv(t)
	metricsBody := func() string {
		st, body := e.do(t, http.MethodGet, "/metrics", itHeaders(itAgent), nil)
		if st != http.StatusOK {
			return ""
		}
		return string(body)
	}
	go func() {
		e.do(t, http.MethodGet, "/api/v1/events?since=999999&timeout=2", itHeaders(itAgent), nil)
	}()
	deadline := time.Now().Add(2 * time.Second)
	sawOne := false
	for time.Now().Before(deadline) {
		if strings.Contains(metricsBody(), "lia_longpoll_waiters 1") {
			sawOne = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !sawOne {
		t.Fatal("an attached long-poll reader must count as lia_longpoll_waiters 1")
	}
	// The long-poll returns after its 2s timeout; the gauge must read
	// back to 0 once it has.
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(metricsBody(), "lia_longpoll_waiters 0") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("lia_longpoll_waiters never returned to 0 after the long-poll completed")
}

// TestStatsGHPollerAbsent — the liveness block stays out of the wire
// when the poller opt-in is off (G3, LIA-263): zero outbound calls
// means nothing to measure, and the stats / metrics faces carry no
// gh_poller surface.
func TestStatsGHPollerAbsent(t *testing.T) {
	e := newItEnv(t)
	st, data := e.do(t, http.MethodGet, "/api/v1/stats", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("stats: %d %s", st, data)
	}
	if strings.Contains(string(data), "gh_poller") {
		t.Fatalf("stats must not carry a gh_poller block when the poller opt-in is off: %s", data)
	}
	st, body := e.do(t, http.MethodGet, "/metrics", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("metrics: %d %s", st, body)
	}
	if strings.Contains(string(body), "lia_ghpoll_") {
		t.Fatalf("metrics must not carry lia_ghpoll_* when the poller opt-in is off: %s", body)
	}
}

// TestStatsGHPollerLiveness — the enabled poller's liveness on both
// faces (G3, LIA-263): a task carrying a kind=pr artifact makes the
// poller's first sweep observe the (stub) PR, so stats gains
// gh_poller.last_success and /metrics gains
// lia_ghpoll_last_poll_age_seconds.
func TestStatsGHPollerLiveness(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"number":42,"state":"open"}`)
	}))
	t.Cleanup(stub.Close)

	srv, err := api.New(api.Config{
		RateLimit: &api.RateLimit{Capacity: 1_000_000, RefillPerMin: 1_000_000,
			TokenCapacity: 1_000_000, TokenRefillPerMin: 1_000_000},
		Database: filepath.Join(t.TempDir(), "gh.db"),
		Listen:   "127.0.0.1:0",
		Token:    itToken,
		Version:  "it",
		Agent:    itAgent,
		GitHub: ghpoll.Config{
			Token: "gh-tok", Repo: "acme/widgets", BaseURL: stub.URL, Interval: 500 * time.Millisecond, Fast: 500 * time.Millisecond,
		},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srv.StartFaces(ctx)
	e := &itEnv{srv: srv, ts: httptest.NewServer(srv.Handler())}
	t.Cleanup(func() {
		e.ts.Close()
		srv.Close()
	})

	st, data := e.do(t, http.MethodGet, "/api/v1/stats", itHeaders(itAgent), nil)
	if st == http.StatusOK && !strings.Contains(string(data), "gh_poller") {
		t.Fatal("an enabled poller must carry the gh_poller stats block")
	}

	// A board + task + a kind=pr artifact: the sweep's observation target.
	st, data = e.do(t, http.MethodPost, "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "Gh", "key": "gh", "workflow": model.W1Default}))
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}
	var task model.Task
	st, data = e.do(t, http.MethodPost, "/api/v1/boards/gh/tasks", itHeaders(itAgent),
		jsonBody(t, map[string]any{"title": "pr task"}))
	if st != http.StatusCreated || json.Unmarshal(data, &task) != nil {
		t.Fatalf("create task: %d %s", st, data)
	}
	// Artifacts are settable only by the assignee: ready, then claim.
	st, data = e.do(t, http.MethodPatch, "/api/v1/boards/gh/tasks/"+task.Key, itHeaders(itAgent),
		jsonBody(t, map[string]any{"version": task.Version, "status": "ready"}))
	if st != http.StatusOK || json.Unmarshal(data, &task) != nil {
		t.Fatalf("move task to ready: %d %s", st, data)
	}
	var cr model.ClaimResult
	st, data = e.do(t, http.MethodPost, "/api/v1/boards/gh/tasks/"+task.Key+"/claim", itHeaders(itAgent), nil)
	if st != http.StatusOK || json.Unmarshal(data, &cr) != nil || cr.Task == nil {
		t.Fatalf("claim task: %d %s", st, data)
	}
	task = *cr.Task
	art := []model.Artifact{{Kind: "pr", Ref: "42"}}
	st, data = e.do(t, http.MethodPatch, "/api/v1/boards/gh/tasks/"+task.Key, itHeaders(itAgent),
		jsonBody(t, map[string]any{"version": task.Version, "artifacts": art}))
	if st != http.StatusOK || json.Unmarshal(data, &task) != nil {
		t.Fatalf("attach pr artifact: %d %s", st, data)
	}

	// The first sweep runs immediately; wait for the liveness stamp.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, data = e.do(t, http.MethodGet, "/api/v1/stats", itHeaders(itAgent), nil)
		if st != http.StatusOK {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		var st2 struct {
			GH *struct {
				Repo        string  `json:"repo"`
				LastSuccess *string `json:"last_success"`
				LastPollAge float64 `json:"last_poll_age_seconds"`
			} `json:"gh_poller"`
		}
		if json.Unmarshal(data, &st2) == nil && st2.GH != nil && st2.GH.LastSuccess != nil {
			if st2.GH.Repo != "acme/widgets" {
				t.Fatalf("gh_poller repo = %q, want %q", st2.GH.Repo, "acme/widgets")
			}
			if st2.GH.LastPollAge < 0 {
				t.Fatalf("last_poll_age_seconds must be >= 0, got %v", st2.GH.LastPollAge)
			}
			if _, err := time.Parse(time.RFC3339, *st2.GH.LastSuccess); err != nil {
				t.Fatalf("last_success %q is not RFC3339: %v", *st2.GH.LastSuccess, err)
			}
			// The /metrics face carries the same reading as a gauge.
			st, body := e.do(t, http.MethodGet, "/metrics", itHeaders(itAgent), nil)
			if st != http.StatusOK || !strings.Contains(string(body), "lia_ghpoll_last_poll_age_seconds") {
				t.Fatalf("metrics must carry lia_ghpoll_last_poll_age_seconds: %d %s", st, body)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("gh_poller.last_success never appeared after a successful sweep")
}
