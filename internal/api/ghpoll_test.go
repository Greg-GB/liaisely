// SPDX-License-Identifier: AGPL-3.0-only

// ghpoll_test.go — M10 Phase 2 wiring (docs/github-integration.md
// §2): cfg.GitHub enabled → the poller runs end to end over the real
// faces (a board event on a PR-carrying task → the re-check → the engine
// → the pr-facts read surface); disabled → the board makes zero outbound
// calls (opt-in by law: no token = no poller = today's loop).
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/ghpoll"
	"github.com/Greg-GB/liaisely/internal/model"
)

// ghEnv is a live server on a fresh database, with the poller's opt-in
// pointed at a stub GitHub.
type ghEnv struct {
	ts   *httptest.Server
	hits *atomic.Int64
}

func newGHEnv(t *testing.T, ghCfg ghpoll.Config) *ghEnv {
	t.Helper()
	hits := &atomic.Int64{}
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "5000")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"number":42,"state":"closed","merged":true,"merged_at":"2026-11-06T10:00:00Z","merge_commit_sha":"c0ffee1"}`)
	}))
	t.Cleanup(gh.Close)
	if ghCfg.Token != "" && ghCfg.BaseURL == "" {
		ghCfg.BaseURL = gh.URL
	}
	srv, err := api.New(api.Config{
		Database: filepath.Join(t.TempDir(), "gh.db"),
		Listen:   "127.0.0.1:0", // not dialed: Handler() is served by httptest
		Token:    itToken,
		Version:  "it",
		Agent:    itAgent,
		GitHub:   ghCfg,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	ctx, cancel := context.WithCancel(context.Background())
	srv.StartFaces(ctx)
	t.Cleanup(func() {
		cancel()
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return &ghEnv{ts: ts, hits: hits}
}

// do is one authenticated REST call (X-Agent it-agent).
func (e *ghEnv) do(t *testing.T, method, path string, body []byte) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+itToken)
	req.Header.Set("X-Agent", itAgent)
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
		t.Fatalf("read %s: %v", path, err)
	}
	return res.StatusCode, data
}

// ghSetup creates board t + task "poll target", moves it to ready,
// claims it, and sets the pr artifact — all through the REST faces. It
// returns the task key.
func (e *ghEnv) ghSetup(t *testing.T) string {
	t.Helper()
	if st, data := e.do(t, "POST", "/api/v1/boards", []byte(`{"name":"t","key":"t"}`)); st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}
	st, data := e.do(t, "POST", "/api/v1/boards/t/tasks", []byte(`{"title":"poll target","priority":2}`))
	if st != http.StatusCreated {
		t.Fatalf("create task: %d %s", st, data)
	}
	var tk struct {
		Key     string `json:"key"`
		Version int    `json:"version"`
	}
	if err := json.Unmarshal(data, &tk); err != nil {
		t.Fatalf("task key: %v", err)
	}
	// backlog → ready (claim is ready-only), then claim.
	patch := func(body string) {
		t.Helper()
		st, data := e.do(t, "PATCH", "/api/v1/boards/t/tasks/"+tk.Key, []byte(body))
		if st != http.StatusOK {
			t.Fatalf("patch %s: %d %s", body, st, data)
		}
		var out struct {
			Version int `json:"version"`
		}
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("patch response: %v", err)
		}
		tk.Version = out.Version
	}
	patch(`{"status":"ready","version":` + itoa(tk.Version) + `}`)
	// The claim response is a ClaimResult ({"task":{...},"held":bool}); the
	// task carries the version the claim bumped.
	st, data = e.do(t, "POST", "/api/v1/boards/t/tasks/"+tk.Key+"/claim", nil)
	if st != http.StatusOK {
		t.Fatalf("claim: %d %s", st, data)
	}
	var claimed struct {
		Task struct {
			Version int `json:"version"`
		} `json:"task"`
	}
	if err := json.Unmarshal(data, &claimed); err != nil {
		t.Fatalf("claim response: %v", err)
	}
	tk.Version = claimed.Task.Version
	patch(`{"artifacts":[{"kind":"pr","ref":"42"}],"version":` + itoa(tk.Version) + `}`)
	return tk.Key
}

func itoa(n int) string { return fmt.Sprintf("%d", n) }

// The poller's happy path, end to end: the setup's board events trigger
// the re-checks, the merged observation lands as a pr fact attributed to
// the poller, and it is readable on the Phase-1 read surface.
func TestGitHubPollerEndToEnd(t *testing.T) {
	e := newGHEnv(t, ghpoll.Config{Token: "tok", Repo: "acme/widgets", Interval: 100 * time.Millisecond, Fast: 20 * time.Millisecond})
	key := e.ghSetup(t)

	deadline := time.Now().Add(5 * time.Second)
	for {
		st, data := e.do(t, "GET", "/api/v1/boards/t/tasks/"+key+"/pr-facts", nil)
		if st != http.StatusOK {
			t.Fatalf("pr-facts: %d %s", st, data)
		}
		var page model.Page[model.PRFact]
		if err := json.Unmarshal(data, &page); err != nil {
			t.Fatalf("decode pr-facts: %v", err)
		}
		if len(page.Items) == 1 && page.Items[0].PR == "42" && page.Items[0].State == model.PRStateMerged {
			if page.Items[0].ReportedBy != model.PollerActor {
				t.Fatalf("reported_by = %q, want %q", page.Items[0].ReportedBy, model.PollerActor)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the poller never reported PR 42: %s", data)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if e.hits.Load() == 0 {
		t.Fatal("the poller made no outbound call")
	}
}

// Opt-in by law: no token → no poller → zero outbound calls, the board
// is byte-for-byte today's loop.
func TestGitHubPollerOffZeroCalls(t *testing.T) {
	e := newGHEnv(t, ghpoll.Config{})
	key := e.ghSetup(t)
	time.Sleep(250 * time.Millisecond) // several fast ticks' worth
	if e.hits.Load() != 0 {
		t.Fatalf("the disabled board made %d outbound call(s)", e.hits.Load())
	}
	st, data := e.do(t, "GET", "/api/v1/boards/t/tasks/"+key+"/pr-facts", nil)
	if st != http.StatusOK {
		t.Fatalf("pr-facts: %d %s", st, data)
	}
	var page model.Page[model.PRFact]
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("decode pr-facts: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("pr-facts must be empty: %+v", page.Items)
	}
}
