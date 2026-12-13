// SPDX-License-Identifier: AGPL-3.0-only

// requestlog_agent_test.go — LIA-37: the request log must record the
// authenticated agent, not the empty string. The agent is resolved in
// auth (a context copy), so it has to ride back on the statusWriter;
// this test proves both identity paths: the shared token's X-Agent, and
// the per-agent token's locked owner (X-Agent ignored).
package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/otlp"
)

// requestAgentsByKey collects the exported request log records and
// returns each record's "agent" attribute, keyed by "METHOD path".
func requestAgentsByKey(logsB [][]byte) map[string]string {
	out := map[string]string{}
	for _, b := range logsB {
		var pl map[string]any
		if err := json.Unmarshal(b, &pl); err != nil {
			continue
		}
		for _, rl := range pl["resourceLogs"].([]any) {
			for _, sl := range rl.(map[string]any)["scopeLogs"].([]any) {
				for _, lr := range sl.(map[string]any)["logRecords"].([]any) {
					lr := lr.(map[string]any)
					body, _ := lr["body"].(map[string]any)["stringValue"].(string)
					var m map[string]any
					if err := json.Unmarshal([]byte(body), &m); err != nil {
						continue
					}
					if m["msg"] != "request" {
						continue
					}
					out[fmt.Sprintf("%v %v", m["method"], m["path"])] =
						fmt.Sprintf("%v", m["agent"])
				}
			}
		}
	}
	return out
}

func TestRequestLogAgent(t *testing.T) {
	var mu sync.Mutex
	var logsB, metsB [][]byte
	lgtn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/v1/logs" || r.URL.Path == "/v1/metrics" {
			mu.Lock()
			if r.URL.Path == "/v1/logs" {
				logsB = append(logsB, b)
			} else {
				metsB = append(metsB, b)
			}
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer lgtn.Close()

	pusher, err := otlp.New(otlp.Config{
		Endpoint:      lgtn.URL,
		ServiceName:   "liaisely",
		FlushInterval: 50 * time.Millisecond,
		Log:           slog.New(slog.NewJSONHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("otlp.New: %v", err)
	}
	log := slog.New(otlp.NewHandler(
		slog.NewJSONHandler(io.Discard, nil), pusher, slog.LevelInfo))

	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	srv, err := api.New(api.Config{
		Database:  filepath.Join(t.TempDir(), "reqlog.db"),
		Listen:    addr,
		Token:     itToken,
		Version:   "it",
		Agent:     itAgent,
		OTLP:      pusher,
		OTLPEvery: 100 * time.Millisecond,
	}, log)
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- srv.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	// The first metrics tick proves the server is up (the listen
	// precedes it).
	for {
		if time.Now().After(deadline) {
			t.Fatalf("no metrics export within 5s")
		}
		mu.Lock()
		up := len(metsB) > 0
		mu.Unlock()
		if up {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 1. shared token + X-Agent: the header is the agent.
	req, _ := http.NewRequest("GET", "http://"+addr+"/api/v1/boards", nil)
	req.Header.Set("Authorization", "Bearer "+itToken)
	req.Header.Set("X-Agent", itAgent)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET boards: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET boards: %d", res.StatusCode)
	}

	// 2. per-agent token: the owner is the agent (X-Agent must be
	//    ignored — the token IS the identity).
	tokenReq, _ := http.NewRequest("POST",
		"http://"+addr+"/api/v1/agents/tok-agent/token", nil)
	tokenReq.Header.Set("Authorization", "Bearer "+itToken)
	tokenReq.Header.Set("X-Agent", itAgent)
	tres, err := http.DefaultClient.Do(tokenReq)
	if err != nil {
		t.Fatalf("issue with token issue: %v", err)
	}
	tb, _ := io.ReadAll(tres.Body)
	tres.Body.Close()
	if tres.StatusCode != http.StatusCreated {
		t.Fatalf("issue token: %d %s", tres.StatusCode, tb)
	}
	var issued struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(tb, &issued); err != nil || issued.Token == "" {
		t.Fatalf("issue token: no token: %s", tb)
	}
	lockedReq, _ := http.NewRequest("GET", "http://"+addr+"/api/v1/stats", nil)
	lockedReq.Header.Set("Authorization", "Bearer "+issued.Token)
	lockedReq.Header.Set("X-Agent", "someone-else") // must be ignored
	lres, err := http.DefaultClient.Do(lockedReq)
	if err != nil {
		t.Fatalf("GET stats: %v", err)
	}
	lres.Body.Close()
	if lres.StatusCode != http.StatusOK {
		t.Fatalf("GET stats: %d", lres.StatusCode)
	}

	// Both request lines must be exported, each with its resolved agent.
	for {
		mu.Lock()
		agents := requestAgentsByKey(logsB)
		mu.Unlock()
		_, a := agents["GET /api/v1/boards"]
		_, b := agents["GET /api/v1/stats"]
		if a && b {
			if got := agents["GET /api/v1/boards"]; got != itAgent {
				t.Fatalf("shared-token request logged agent %q, want %q",
					got, itAgent)
			}
			if got := agents["GET /api/v1/stats"]; got != "tok-agent" {
				t.Fatalf("locked-token request logged agent %q, want %q",
					got, "tok-agent")
			}
			break
		}
		if time.Now().After(deadline) {
			mu.Lock()
			agents := requestAgentsByKey(logsB)
			mu.Unlock()
			t.Fatalf("request lines not exported with agents: %v", agents)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if err := <-runErr; err != nil && ctx.Err() == nil {
		t.Fatalf("Run: %v", err)
	}
}
