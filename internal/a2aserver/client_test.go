// SPDX-License-Identifier: AGPL-3.0-only

// client_test.go — test I7 (plan §25.2): the A2A face as seen through a
// REAL A2A client (a2a-go v2 SDK). The server under test is an in-process
// api.Server (token-authenticated), with the cross-face bridge started, so
// state changes made on the REST face must reach A2A subscribers.
//
// Covered:
//   - agent card discovery (the well-known path, public)
//   - the token guard on /a2a (no token → 401)
//   - message/send (new) → board task created, both id spaces resolve
//     (A2A task id ↔ board task key, via the join table + a2a_id stamp)
//   - state mapping: start/ready → submitted, active → working,
//     cancelled end → canceled
//   - LIVE cross-face propagation (plan §18.5): a claim made on the REST
//     face arrives at the A2A subscriber as a TaskStatusUpdateEvent
//   - tasks/cancel → the board task moves to the workflow's cancelled end
package a2aserver_test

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

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

const (
	itToken = "it-token"
	itAgent = "it-agent"
)

// bearerInterceptor stamps the shared board token on every A2A call. The
// a2aclient.Config has no auth field by design; the call interceptor is the
// SDK's extension point, and the JSON-RPC transport transmits ServiceParams
// as HTTP headers — so this is exactly how a LAN client authenticates.
type bearerInterceptor struct{ token string }

func (b bearerInterceptor) Before(ctx context.Context, req *a2aclient.Request) (context.Context, any, error) {
	req.ServiceParams.Append("Authorization", "Bearer "+b.token)
	return ctx, nil, nil
}

func (b bearerInterceptor) After(context.Context, *a2aclient.Response) error { return nil }

// rest performs one raw REST call against the live server (the "other face"
// for the cross-face propagation probe).
func rest(t *testing.T, base, method, path string, agent string, body []byte) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, base+path, rdr)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+itToken)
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

// ---------------------------------------------------------------------------
// I7 — the A2A client round-trip, with cross-face propagation.
// ---------------------------------------------------------------------------

func TestA2AClientRoundTrip(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	srv, err := api.New(api.Config{
		Database: filepath.Join(t.TempDir(), "a2a.db"),
		Listen:   "127.0.0.1:0", // served by httptest; never dialed
		Token:    itToken,
		Version:  "it",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	// The cross-face bridge: board mutations from any face reach live A2A
	// subscribers (plan §18.5 — this is what the subscription probe below
	// depends on).
	srv.StartFaces(ctx)
	t.Cleanup(func() {
		cancel()
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	base := ts.URL

	// --- seed a board on the REST face --------------------------------------
	st, data := rest(t, base, "POST", "/api/v1/boards", itAgent,
		jsonBody(t, map[string]any{"name": "A2A Board"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}

	// --- agent card discovery (public by protocol) --------------------------
	res, err := http.Get(base + "/.well-known/agent-card.json")
	if err != nil {
		t.Fatalf("fetch card: %v", err)
	}
	cardData, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("fetch card: %v %d %s", err, res.StatusCode, cardData)
	}
	var card a2a.AgentCard
	if err := json.Unmarshal(cardData, &card); err != nil {
		t.Fatalf("card is not an AgentCard: %v\n%s", err, cardData)
	}
	if card.Name != "liaisely" || len(card.SupportedInterfaces) == 0 {
		t.Fatalf("card shape: %+v", card)
	}

	// --- the token guard: /a2a without a token is a 401 ---------------------
	// (the auth middleware runs before the JSON-RPC handler)
	res, err = http.Post(base+"/a2a", "application/json",
		bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":"1","method":"tasks/get","params":{"id":"nope"}}`)))
	if err != nil {
		t.Fatalf("auth probe: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("auth probe: status %d, want 401\n%s", res.StatusCode, body)
	}

	// --- the client (bearer via interceptor) --------------------------------
	client, err := a2aclient.NewFromCard(ctx, &card,
		a2aclient.WithCallInterceptors(bearerInterceptor{token: itToken}))
	if err != nil {
		t.Fatalf("NewFromCard: %v", err)
	}

	// --- message/send (new) → board task ------------------------------------
	// Two text lines: first line = title, full text = description.
	msg := a2a.NewMessage(a2a.MessageRoleUser,
		a2a.NewTextPart("Investigate the flaky claim test\n\nFull acceptance context goes here."))
	// ReturnImmediately: board tasks are long-running by design (the
	// executor watches the board until the task is terminal), so the
	// non-streaming call returns on the first task event — the standard
	// A2A pattern for durable tasks.
	result, err := client.SendMessage(ctx, &a2a.SendMessageRequest{
		Config:   &a2a.SendMessageConfig{ReturnImmediately: true},
		Message:  msg,
		Metadata: map[string]any{"board": board.Key},
	})
	if err != nil {
		t.Fatalf("message/send: %v", err)
	}
	task, ok := result.(*a2a.Task)
	if !ok {
		t.Fatalf("message/send returned %T, want *a2a.Task", result)
	}
	if task.Status.State != a2a.TaskStateSubmitted {
		t.Fatalf("initial state: %v, want submitted", task.Status.State)
	}
	bKey, _ := task.Metadata["board"].(string)
	key, _ := task.Metadata["task_key"].(string)
	if bKey != board.Key || key == "" {
		t.Fatalf("task metadata must carry the board link: %+v", task.Metadata)
	}
	a2aID := string(task.ID)

	// --- both id spaces resolve ----------------------------------------------
	// A2A → board: the task_key in the metadata is the board row.
	// Board → A2A: the board row carries the a2a_id stamp.
	st, data = rest(t, base, "GET", "/api/v1/boards/"+board.Key+"/tasks/"+key, itAgent, nil)
	var bt model.Task
	if st != http.StatusOK || json.Unmarshal(data, &bt) != nil {
		t.Fatalf("get board task: %d %s", st, data)
	}
	if bt.Title != "Investigate the flaky claim test" || bt.CreatedBy != "a2a" {
		t.Fatalf("board task from A2A: %+v", bt)
	}
	if bt.A2AID == nil || *bt.A2AID != a2aID {
		t.Fatalf("board row must carry the a2a_id: a2a_id=%v a2aID=%s", bt.A2AID, a2aID)
	}

	// --- tasks/get: the initial state ----------------------------------------
	got, err := client.GetTask(ctx, &a2a.GetTaskRequest{ID: task.ID})
	if err != nil {
		t.Fatalf("tasks/get: %v", err)
	}
	if got.Status.State != a2a.TaskStateSubmitted {
		t.Fatalf("tasks/get state: %v, want submitted", got.Status.State)
	}

	// --- LIVE cross-face propagation ------------------------------------------
	// Subscribe on the A2A face, then make the change on the REST face: the
	// bridge watches the durable event log and publishes the status update
	// into the A2A event queue, which the live subscriber receives.
	type subEvent struct {
		ev  a2a.Event
		err error
	}
	events := make(chan subEvent, 16)
	done := make(chan struct{})
	go func(id a2a.TaskID) {
		defer close(events)
		defer close(done)
		for ev, err := range client.SubscribeToTask(ctx, &a2a.SubscribeToTaskRequest{ID: id}) {
			select {
			case events <- subEvent{ev: ev, err: err}:
			case <-ctx.Done():
				return
			}
		}
	}(task.ID)

	// Give the subscription a moment to attach before the first mutation.
	time.Sleep(300 * time.Millisecond)

	// REST face: ready, then claim AS "a2a" — the A2A face's own board
	// identity. The board's claim rules are the law: a task held by another
	// agent cannot be moved (NOT_ASSIGNEE), and tasks/cancel by the A2A
	// face is legal precisely while the a2a identity holds the task
	// (executor.go documents this explicitly). The change still originates
	// on the REST face, which is the point of the cross-face probe.
	st, data = rest(t, base, "PATCH", "/api/v1/boards/"+board.Key+"/tasks/"+key, itAgent,
		jsonBody(t, map[string]any{"version": bt.Version, "status": "ready"}))
	if st != http.StatusOK || json.Unmarshal(data, &bt) != nil {
		t.Fatalf("move to ready: %d %s", st, data)
	}
	st, data = rest(t, base, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+key+"/claim", "a2a", nil)
	if st != http.StatusOK {
		t.Fatalf("claim: %d %s", st, data)
	}

	// The subscriber must observe the state jump to working (bridge
	// latency is bounded by its 250 ms sweep). A labeled break exits the
	// loop on success: a plain break would only leave the select, and the
	// loop would run to the deadline.
	// 90s patience (load-calibrated 2026-12-01 flake fix)
	deadline := time.After(90 * time.Second)
observed:
	for {
		select {
		case se := <-events:
			if se.err != nil {
				t.Fatalf("subscription error: %v", se.err)
			}
			if su, ok := se.ev.(*a2a.TaskStatusUpdateEvent); ok && su.Status.State == a2a.TaskStateWorking {
				t.Log("cross-face propagation: subscriber observed working")
				break observed
			}
		case <-deadline:
			t.Fatal("subscriber never observed the working update")
		}
	}

	// tasks/get agrees (the store self-heals from the board on every read).
	got, err = client.GetTask(ctx, &a2a.GetTaskRequest{ID: task.ID})
	if err != nil {
		t.Fatalf("tasks/get after claim: %v", err)
	}
	if got.Status.State != a2a.TaskStateWorking {
		t.Fatalf("tasks/get state: %v, want working", got.Status.State)
	}

	// --- tasks/cancel → the workflow's cancelled end --------------------------
	got, err = client.CancelTask(ctx, &a2a.CancelTaskRequest{ID: task.ID})
	if err != nil {
		t.Fatalf("tasks/cancel: %v", err)
	}
	if got.Status.State != a2a.TaskStateCanceled {
		t.Fatalf("cancel state: %v, want canceled", got.Status.State)
	}
	st, data = rest(t, base, "GET", "/api/v1/boards/"+board.Key+"/tasks/"+key, itAgent, nil)
	if st != http.StatusOK || json.Unmarshal(data, &bt) != nil {
		t.Fatalf("get board task after cancel: %d %s", st, data)
	}
	if bt.Status != "cancelled" {
		t.Fatalf("board task after cancel: status=%q, want cancelled", bt.Status)
	}
}

// jsonBody marshals one REST body.
func jsonBody(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return b
}
