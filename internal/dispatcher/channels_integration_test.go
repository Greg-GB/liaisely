// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// channels_integration_test.go — the D2 gate (plan M6 §5) over the real
// wire: a live board server (httptest), a real dispatcher process, and
// the REAL channel adapters pointed at fake channel HTTP services.
// It proves the two-layer delivery end to end:
//
//   - R4 wakes each agent through its own channel (hermes → a run,
//     opencode → a session prompt); the wake rows are recorded with
//     their traceable handles (run id / session id)
//   - an agent without a channel gets the no_channel suppression
//   - injected failure: both channel services go down → layer 1 is
//     STILL posted (the comment is the durable layer) and the wake
//     rows are channel_down
package dispatcher_test

import (
	"context"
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
	"github.com/Greg-GB/liaisely/internal/dispatcher"
	"github.com/Greg-GB/liaisely/internal/dispatcher/channels"
	"github.com/Greg-GB/liaisely/internal/model"
)

// ---- fake channel services (minimal, dispatcher-side) ------------------------

// fakeChannelOC is the bare OpenCode service the adapter needs: session
// list (empty), create, prompt (always "steer"), active probe.
func fakeChannelOC(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	seq := 0
	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[]}`)
	})
	mux.HandleFunc("POST /api/session", func(w http.ResponseWriter, r *http.Request) {
		seq++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":{"id":"ses_fake%d"}}`, seq)
	})
	mux.HandleFunc("POST /api/session/{id}/prompt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":{"id":"msg_fake%d","sessionID":"%s","delivery":"steer"}}`, seq, r.PathValue("id"))
	})
	mux.HandleFunc("PUT /api/session/{id}/environment", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

// fakeChannelHM is the bare Hermes API server: run start (202), run
// status (always "running"), health.
func fakeChannelHM(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/runs", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"run_id":"run_1"}`)
	})
	mux.HandleFunc("GET /v1/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"run_id":"%s","status":"running"}`, r.PathValue("id"))
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

// deliveryFor returns the newest layer-2 wake row for (agent, task).
func deliveryFor(t *testing.T, st *dispatcher.State, agent, task string) (dispatcher.Delivery, bool) {
	t.Helper()
	all, err := st.ListDeliveries(context.Background(), 0)
	if err != nil {
		t.Fatalf("list deliveries: %v", err)
	}
	for _, d := range all {
		if d.Layer == dispatcher.LayerWake && d.Agent == agent && d.Task == task {
			return d, true
		}
	}
	return dispatcher.Delivery{}, false
}

func layer1At(t *testing.T, comments []model.Comment, agent string) bool {
	t.Helper()
	for _, c := range comments {
		if c.Author == "dispatcher" && c.At != nil && *c.At == agent {
			return true
		}
	}
	return false
}

// TestD2_ChannelsIntegration is the D2 gate: the rule fires, the wake
// goes through the real adapters to the fake channel services, the rows
// are recorded — and a channel outage degrades to layer 1 only.
func TestD2_ChannelsIntegration(t *testing.T) {
	e := newItEnv(t)
	ctx := context.Background()

	ocSrv := fakeChannelOC(t)
	hmSrv := fakeChannelHM(t)

	oc, err := channels.NewOpenCode(channels.OpenCodeConfig{URL: ocSrv.URL})
	if err != nil {
		t.Fatalf("NewOpenCode: %v", err)
	}
	hm, err := channels.NewHermes(channels.HermesConfig{URL: hmSrv.URL})
	if err != nil {
		t.Fatalf("NewHermes: %v", err)
	}

	// "opencode" must be alive (liveness = a recent authenticated
	// request) to enter the R4 target set — on the board's own roster
	// (M11, LIA-129), which a request to the board establishes.
	opencode := api.NewRemote(e.srv.ts.URL, itToken, "opencode")
	if _, err := opencode.Who(ctx); err != nil {
		t.Fatalf("opencode who: %v", err)
	}
	if _, err := opencode.WhoBoard(ctx, e.board.Key); err != nil {
		t.Fatalf("opencode who board: %v", err)
	}

	statePath := filepath.Join(t.TempDir(), "dispatch.db")
	st, err := dispatcher.Open(statePath)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	cfg := dispatcher.Config{
		Board:       e.board.Key,
		Tick:        100 * time.Millisecond,
		WaitTimeout: 50 * time.Millisecond,
		// The test fires several R4 pushes within seconds; raise the
		// caps (unit-tested separately) so the gate sees the rules.
		AgentCap:  5,
		GlobalCap: 10,
		Channels: map[string]channels.Channel{
			"hermes":   hm,
			"opencode": oc,
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	d := dispatcher.New(api.NewRemote(e.srv.ts.URL, itToken, dispatcher.Identity), st, cfg)
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := d.Run(runCtx); err != nil && runCtx.Err() == nil {
			t.Errorf("Run: %v", err)
		}
	}()
	waitFor(t, "seeded", wirePatience, func() bool {
		select {
		case <-d.Seeded:
			return true
		default:
			return false
		}
	})

	// The round-robin order over the sorted idle set [hermes, opencode,
	// setup] (setup = the setup client, alive from its requests):
	//   t1 → hermes    (hermes channel → run, queued)
	//   t2 → opencode  (opencode channel → session prompt, steer→delivered)
	//   t3 → setup     (no channel → suppressed/no_channel)
	//   t4 → hermes    (channel down AFTER the outage → channel_down)
	// t4 is created only after the outage, so its event cannot be
	// consumed while the channel services are still up.
	tasks := make([]*model.Task, 4)
	for i := 0; i < 3; i++ {
		tsk, err := e.setup.CreateTask(ctx, e.board.Key,
			model.TaskSpec{Title: fmt.Sprintf("d2 task %d", i+1)}, "setup")
		if err != nil {
			t.Fatalf("create task %d: %v", i+1, err)
		}
		if _, err := e.setup.MoveTask(ctx, e.board.Key, tsk.Key, "ready", "", &tsk.Version, "setup"); err != nil {
			t.Fatalf("move task %d: %v", i+1, err)
		}
		tasks[i] = tsk
	}

	// t1 → hermes: wake row via the hermes channel (run recorded).
	waitFor(t, "t1 wake row (hermes)", wirePatience, func() bool {
		dl, ok := deliveryFor(t, st, "hermes", tasks[0].Key)
		return ok && dl.Channel == "hermes"
	})
	if dl, _ := deliveryFor(t, st, "hermes", tasks[0].Key); dl.Status != "queued" || !strings.Contains(dl.Detail, "run_1") {
		t.Fatalf("t1 wake row = %+v, want queued with the run id", dl)
	}
	waitFor(t, "t1 layer-1 comment", wirePatience, func() bool {
		return layer1At(t, e.commentsOn(t, tasks[0].Key), "hermes")
	})

	// t2 → opencode: wake row via the opencode channel (session prompt,
	// steer → delivered, session id recorded).
	waitFor(t, "t2 wake row (opencode)", wirePatience, func() bool {
		dl, ok := deliveryFor(t, st, "opencode", tasks[1].Key)
		return ok && dl.Channel == "opencode"
	})
	if dl, _ := deliveryFor(t, st, "opencode", tasks[1].Key); dl.Status != "delivered" || !strings.Contains(dl.Detail, "ses_fake") {
		t.Fatalf("t2 wake row = %+v, want delivered with the session id", dl)
	}

	// t3 → setup: no channel configured → suppressed/no_channel.
	waitFor(t, "t3 wake row (setup, no channel)", 5*time.Second, func() bool {
		dl, ok := deliveryFor(t, st, "setup", tasks[2].Key)
		return ok && dl.Status == "suppressed"
	})
	if dl, _ := deliveryFor(t, st, "setup", tasks[2].Key); dl.Detail != "no_channel" {
		t.Fatalf("t3 wake row = %+v, want suppressed/no_channel", dl)
	}

	// Outage: both channel services go down.
	ocSrv.Close()
	hmSrv.Close()

	// t4 → hermes again: created only NOW (after the outage), so its
	// event is consumed while the channel is down. Layer 1 STILL posts;
	// the wake row is channel_down (the transport failure is recorded,
	// never fatal).
	t4, err := e.setup.CreateTask(ctx, e.board.Key, model.TaskSpec{Title: "d2 task 4"}, "setup")
	if err != nil {
		t.Fatalf("create task 4: %v", err)
	}
	if _, err := e.setup.MoveTask(ctx, e.board.Key, t4.Key, "ready", "", &t4.Version, "setup"); err != nil {
		t.Fatalf("move task 4: %v", err)
	}
	tasks[3] = t4
	waitFor(t, "t4 wake row (channel down)", wirePatience, func() bool {
		dl, ok := deliveryFor(t, st, "hermes", tasks[3].Key)
		return ok && dl.Status == "channel_down"
	})
	if dl, _ := deliveryFor(t, st, "hermes", tasks[3].Key); dl.Channel != "hermes" {
		t.Fatalf("t4 wake row = %+v, want channel hermes", dl)
	}
	waitFor(t, "t4 layer-1 comment (posted despite outage)", wirePatience, func() bool {
		return layer1At(t, e.commentsOn(t, tasks[3].Key), "hermes")
	})

	cancel()
	<-done
	st.Close()
}
