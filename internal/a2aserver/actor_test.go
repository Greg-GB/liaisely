// SPDX-License-Identifier: AGPL-3.0-only

// actor_test.go — LIA-165: A2A mutations carry per-caller attribution.
// The host auth layer resolves the bearer to a per-call identity (a
// per-agent token's locked owner, or X-Agent on the shared token); the
// executor prefers it, then the host default agent (Config.Agent), then
// the face identity "a2a". The tests run the real API server + a real
// A2A client, same harness as client_test.go.
package a2aserver_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// headerInterceptor stamps the bearer token (and any extra headers, e.g.
// X-Agent) on every A2A call — the JSON-RPC transport transmits
// ServiceParams as HTTP headers.
type headerInterceptor struct {
	token string
	hdr   map[string]string
}

func (h headerInterceptor) Before(ctx context.Context, req *a2aclient.Request) (context.Context, any, error) {
	if h.token != "" {
		req.ServiceParams.Append("Authorization", "Bearer "+h.token)
	}
	for k, v := range h.hdr {
		req.ServiceParams.Append(k, v)
	}
	return ctx, nil, nil
}

func (h headerInterceptor) After(context.Context, *a2aclient.Response) error { return nil }

// newA2AServer stands up an in-process API server (token itToken) with the
// given host default agent.
func newA2AServer(t *testing.T, hostAgent string) string {
	t.Helper()
	_, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	srv, err := api.New(api.Config{
		Database: filepath.Join(t.TempDir(), "actor.db"),
		Listen:   "127.0.0.1:0",
		Token:    itToken,
		Version:  "it",
		Agent:    hostAgent,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts.URL
}

// newA2ATask sends one message (ReturnImmediately) over the A2A face and
// returns the board task it created, read back through the REST face.
func newA2ATask(t *testing.T, base, boardKey string, hci headerInterceptor) model.Task {
	t.Helper()
	ctx := t.Context()
	res, err := http.Get(base + "/.well-known/agent-card.json")
	if err != nil {
		t.Fatalf("fetch card: %v", err)
	}
	cardData, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("fetch card: %v %d", err, res.StatusCode)
	}
	var card a2a.AgentCard
	if err := json.Unmarshal(cardData, &card); err != nil {
		t.Fatalf("card is not an AgentCard: %v", err)
	}
	client, err := a2aclient.NewFromCard(ctx, &card, a2aclient.WithCallInterceptors(hci))
	if err != nil {
		t.Fatalf("NewFromCard: %v", err)
	}
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Actor probe task"))
	result, err := client.SendMessage(ctx, &a2a.SendMessageRequest{
		Config:   &a2a.SendMessageConfig{ReturnImmediately: true},
		Message:  msg,
		Metadata: map[string]any{"board": boardKey},
	})
	if err != nil {
		t.Fatalf("message/send: %v", err)
	}
	task, ok := result.(*a2a.Task)
	if !ok {
		t.Fatalf("message/send returned %T, want *a2a.Task", result)
	}
	key, _ := task.Metadata["task_key"].(string)
	if key == "" {
		t.Fatalf("task metadata missing task_key: %+v", task.Metadata)
	}
	st, data := rest(t, base, "GET", "/api/v1/boards/"+boardKey+"/tasks/"+key, itAgent, nil)
	var bt model.Task
	if st != http.StatusOK || json.Unmarshal(data, &bt) != nil {
		t.Fatalf("get board task: %d %s", st, data)
	}
	return bt
}

// seedBoard creates one board and returns its key.
func seedBoard(t *testing.T, base, name string) string {
	t.Helper()
	st, data := rest(t, base, "POST", "/api/v1/boards", itAgent, jsonBody(t, map[string]any{"name": name}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	return board.Key
}

// newAgentToken mints a per-agent token for agent via the REST admin route
// (shared token required).
func newAgentToken(t *testing.T, base, agent string) string {
	t.Helper()
	st, data := rest(t, base, "POST", "/api/v1/agents/"+agent+"/token", itAgent, nil)
	if st != http.StatusCreated {
		t.Fatalf("mint agent token: %d %s", st, data)
	}
	var out struct {
		Token string `json:"token"`
	}
	if json.Unmarshal(data, &out) != nil || out.Token == "" {
		t.Fatalf("mint agent token shape: %s", data)
	}
	return out.Token
}

func TestA2AActorPerAgentToken(t *testing.T) {
	// A per-agent token is a LOCKED identity: the mutation is stamped
	// with the token's owner, and an X-Agent header cannot re-stamp it.
	base := newA2AServer(t, "")
	board := seedBoard(t, base, "Actor Board")
	aliceTok := newAgentToken(t, base, "a2a-alice")

	bt := newA2ATask(t, base, board, headerInterceptor{
		token: aliceTok,
		hdr:   map[string]string{"X-Agent": "an-imposter"},
	})
	if bt.CreatedBy != "a2a-alice" {
		t.Fatalf("created_by=%q, want a2a-alice (locked token owner wins over X-Agent)", bt.CreatedBy)
	}
}

func TestA2AActorSharedTokenXAgent(t *testing.T) {
	// On the shared token, X-Agent IS the per-call identity (the same
	// trust model as every other REST mutation).
	base := newA2AServer(t, "")
	board := seedBoard(t, base, "Actor Board")

	bt := newA2ATask(t, base, board, headerInterceptor{
		token: itToken,
		hdr:   map[string]string{"X-Agent": "a2a-carol"},
	})
	if bt.CreatedBy != "a2a-carol" {
		t.Fatalf("created_by=%q, want a2a-carol", bt.CreatedBy)
	}
}

func TestA2AActorHostDefault(t *testing.T) {
	// Identity-less request (shared token, no X-Agent) with a host default
	// agent configured: the host default seeds the mutation, like the MCP
	// face.
	base := newA2AServer(t, "a2a-host")
	board := seedBoard(t, base, "Actor Board")

	bt := newA2ATask(t, base, board, headerInterceptor{token: itToken})
	if bt.CreatedBy != "a2a-host" {
		t.Fatalf("created_by=%q, want a2a-host", bt.CreatedBy)
	}
}

func TestA2AActorFaceFallback(t *testing.T) {
	// Identity-less request, no host default: the face identity remains
	// the last rung, so the audit trail still names who did what.
	base := newA2AServer(t, "")
	board := seedBoard(t, base, "Actor Board")

	bt := newA2ATask(t, base, board, headerInterceptor{token: itToken})
	if bt.CreatedBy != "a2a" {
		t.Fatalf("created_by=%q, want a2a", bt.CreatedBy)
	}
}

func TestA2ACancelStampedWithCaller(t *testing.T) {
	// tasks/cancel stamps the move event with the caller's identity too.
	base := newA2AServer(t, "")
	board := seedBoard(t, base, "Actor Board")
	aliceTok := newAgentToken(t, base, "a2a-alice")

	bt := newA2ATask(t, base, board, headerInterceptor{token: aliceTok})
	key := bt.Key
	if bt.CreatedBy != "a2a-alice" {
		t.Fatalf("created_by=%q, want a2a-alice", bt.CreatedBy)
	}

	// The move law: only the holder can move the task. Claim as the same
	// identity the cancel will carry, so the cancel is legal.
	st, data := rest(t, base, "PATCH", "/api/v1/boards/"+board+"/tasks/"+key, itAgent,
		jsonBody(t, map[string]any{"version": bt.Version, "status": "ready"}))
	if st != http.StatusOK || json.Unmarshal(data, &bt) != nil {
		t.Fatalf("move to ready: %d %s", st, data)
	}
	st, data = rest(t, base, "POST", "/api/v1/boards/"+board+"/tasks/"+key+"/claim", "a2a-alice", nil)
	if st != http.StatusOK {
		t.Fatalf("claim: %d %s", st, data)
	}

	// Cancel over the A2A face with the same (locked) identity.
	ctx := t.Context()
	res, err := http.Get(base + "/.well-known/agent-card.json")
	if err != nil {
		t.Fatalf("fetch card: %v", err)
	}
	cardData, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("fetch card: %v %d", err, res.StatusCode)
	}
	var card a2a.AgentCard
	if err := json.Unmarshal(cardData, &card); err != nil {
		t.Fatalf("card is not an AgentCard: %v", err)
	}
	client, err := a2aclient.NewFromCard(ctx, &card, a2aclient.WithCallInterceptors(headerInterceptor{token: aliceTok}))
	if err != nil {
		t.Fatalf("NewFromCard: %v", err)
	}
	if bt.A2AID == nil {
		t.Fatalf("board row missing a2a_id: %+v", bt)
	}
	if _, err := client.CancelTask(ctx, &a2a.CancelTaskRequest{ID: a2a.TaskID(*bt.A2AID)}); err != nil {
		t.Fatalf("tasks/cancel: %v", err)
	}

	// The activity log must show the cancel move under the caller's
	// identity, not the face fallback.
	st, data = rest(t, base, "GET", "/api/v1/events?since=0&timeout=0&board="+board, itAgent, nil)
	if st != http.StatusOK {
		t.Fatalf("events: %d %s", st, data)
	}
	var out struct {
		Items []model.Event `json:"items"`
	}
	if json.Unmarshal(data, &out) != nil {
		t.Fatalf("events shape: %s", data)
	}
	events := out.Items
	found := false
	for _, ev := range events {
		if ev.Kind == model.EventTaskMoved && ev.Actor == "a2a-alice" && ev.Task != nil && *ev.Task == key {
			found = true
		}
	}
	if !found {
		t.Fatalf("no task-moved event under actor a2a-alice for %s (events: %d)", key, len(events))
	}
}
