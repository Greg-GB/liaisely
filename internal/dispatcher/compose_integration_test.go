// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// compose_integration_test.go — the E1 gate over the real wire (LIA-2):
// a live board server (httptest), a real dispatcher process, and the
// REAL hermes channel adapter pointed at a capturing fake API server.
// The gate proves:
//
//   - a task with description + a blockee + a comment gets the four-part
//     briefing in the wake body (Task, Description, Deps, Recent + loop
//     conventions), first line still the greppable template
//   - a bare task's wake is byte-identical to the pre-E1 template inside
//     the adapter's documented wrapper
//   - the layer-1 board comment keeps the template verbatim in both cases
package dispatcher_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/dispatcher"
	"github.com/Greg-GB/liaisely/internal/dispatcher/channels"
	"github.com/Greg-GB/liaisely/internal/model"
)

// hmCapture is a fake hermes API server that records every
// POST /v1/runs body (the wake text rides in input[0].content).
type hmCapture struct {
	ts   *httptest.Server
	mu   sync.Mutex
	bods []json.RawMessage
}

func newHMCapture(t *testing.T) *hmCapture {
	t.Helper()
	c := &hmCapture{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/runs", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("capture: read body: %v", err)
		} else {
			c.mu.Lock()
			c.bods = append(c.bods, b)
			c.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"run_id":"run_e1"}`)
	})
	mux.HandleFunc("GET /v1/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"run_id":"%s","status":"complete"}`, r.PathValue("id"))
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})
	c.ts = httptest.NewServer(mux)
	t.Cleanup(c.ts.Close)
	return c
}

// contents returns the wake text (input[0].content) of every captured
// run start, in order.
func (c *hmCapture) contents() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, b := range c.bods {
		var req struct {
			Input []struct {
				Content string `json:"content"`
			} `json:"input"`
		}
		if json.Unmarshal(b, &req) != nil || len(req.Input) == 0 {
			continue
		}
		out = append(out, req.Input[0].Content)
	}
	return out
}

// TestE1_BriefingWake is the E1 gate: the R4 wake carries the briefing
// (or the byte-identical template for a bare task), and layer 1 keeps
// the template in both cases.
func TestE1_BriefingWake(t *testing.T) {
	e := newItEnv(t)
	ctx := context.Background()

	cap := newHMCapture(t)
	hm, err := channels.NewHermes(channels.HermesConfig{URL: cap.ts.URL})
	if err != nil {
		t.Fatalf("NewHermes: %v", err)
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
		Triage:      dispatcher.TriageOff,
		// The test fires several R4 pushes within seconds; raise the
		// caps (unit-tested separately) so the gate sees the rules.
		AgentCap:  5,
		GlobalCap: 10,
		Channels:  map[string]channels.Channel{"hermes": hm},
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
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

	// Fixtures: T has a description, a comment and the blockee W;
	// bare1/bare2 are fresh empty tasks. Round-robin over the sorted
	// idle set [hermes, setup]: T → hermes, bare1 → setup (suppressed,
	// no channel), bare2 → hermes.
	tsk, err := e.setup.CreateTask(ctx, e.board.Key, model.TaskSpec{
		Title:       "E1 briefing",
		Description: "Wakes carry a context pack, not a template prompt.",
	}, "setup")
	if err != nil {
		t.Fatalf("create T: %v", err)
	}
	w1, err := e.setup.CreateTask(ctx, e.board.Key, model.TaskSpec{
		Title:     "waiter",
		BlockedBy: []string{tsk.Key},
	}, "setup")
	if err != nil {
		t.Fatalf("create W: %v", err)
	}
	if _, err := e.setup.AddComment(ctx, e.board.Key, tsk.Key, "context: the composer ships with LIA-2", "", "setup"); err != nil {
		t.Fatalf("comment on T: %v", err)
	}
	bare1, err := e.setup.CreateTask(ctx, e.board.Key, model.TaskSpec{Title: "bare 1"}, "setup")
	if err != nil {
		t.Fatalf("create bare1: %v", err)
	}
	bare2, err := e.setup.CreateTask(ctx, e.board.Key, model.TaskSpec{Title: "bare 2"}, "setup")
	if err != nil {
		t.Fatalf("create bare2: %v", err)
	}
	if _, err := e.setup.MoveTask(ctx, e.board.Key, tsk.Key, "ready", "", &tsk.Version, "setup"); err != nil {
		t.Fatalf("move T: %v", err)
	}
	if _, err := e.setup.MoveTask(ctx, e.board.Key, bare1.Key, "ready", "", &bare1.Version, "setup"); err != nil {
		t.Fatalf("move bare1: %v", err)
	}
	if _, err := e.setup.MoveTask(ctx, e.board.Key, bare2.Key, "ready", "", &bare2.Version, "setup"); err != nil {
		t.Fatalf("move bare2: %v", err)
	}

	template := func(key string) string {
		return fmt.Sprintf("[liaisely:work-ready] %s is ready — @hermes it is available to claim.", key)
	}

	// T → hermes: the wake row lands and the briefing is captured.
	waitFor(t, "T wake row (hermes)", wirePatience, func() bool {
		dl, ok := deliveryFor(t, st, "hermes", tsk.Key)
		return ok && dl.Channel == "hermes"
	})
	var briefing string
	waitFor(t, "T wake captured", wirePatience, func() bool {
		c := cap.contents()
		if len(c) < 1 {
			return false
		}
		briefing = c[0]
		return strings.Contains(briefing, tsk.Key)
	})
	for _, part := range []string{
		template(tsk.Key), // first line: still the greppable template
		"Task: E1 briefing",
		"Description:",
		"Wakes carry a context pack, not a template prompt.",
		"Deps:",
		fmt.Sprintf("blocks %s (backlog)", w1.Key),
		"Recent:",
		"comment setup:",
		"moved backlog→ready by setup",
		"Loop (LIA-1):",
	} {
		if !strings.Contains(briefing, part) {
			t.Fatalf("T wake missing %q:\n%s", part, briefing)
		}
	}
	// Layer 1 keeps the template verbatim (the seed comment + the mention).
	cs := e.commentsOn(t, tsk.Key)
	var mention *model.Comment
	for i := range cs {
		if cs[i].Author == "dispatcher" {
			mention = &cs[i]
		}
	}
	if mention == nil || mention.Body != template(tsk.Key) || mention.At == nil || *mention.At != "hermes" {
		t.Fatalf("T layer-1 mention = %+v, want the exact template @hermes", mention)
	}

	// bare1 → setup: suppressed/no_channel (no wake captured for it).
	waitFor(t, "bare1 wake row (setup, no channel)", 5*time.Second, func() bool {
		dl, ok := deliveryFor(t, st, "setup", bare1.Key)
		return ok && dl.Status == "suppressed"
	})

	// bare2 → hermes: the wake is the byte-identical template inside
	// the adapter's documented wrapper.
	waitFor(t, "bare2 wake row (hermes)", wirePatience, func() bool {
		dl, ok := deliveryFor(t, st, "hermes", bare2.Key)
		return ok && dl.Channel == "hermes"
	})
	var bare string
	waitFor(t, "bare2 wake captured", wirePatience, func() bool {
		c := cap.contents()
		if len(c) < 2 {
			return false
		}
		bare = c[1]
		return strings.Contains(bare, bare2.Key)
	})
	const noticeMarker = "Board notice:\n\n"
	const actMarker = "\n\nAct on this notice"
	n1 := strings.Index(bare, noticeMarker)
	n2 := strings.Index(bare, actMarker)
	if n1 < 0 || n2 < 0 || n2 < n1+len(noticeMarker) {
		t.Fatalf("bare wake is not in the documented wrapper shape:\n%s", bare)
	}
	if section := bare[n1+len(noticeMarker) : n2]; section != template(bare2.Key) {
		t.Fatalf("bare wake notice section = %q, want the byte-identical template %q", section, template(bare2.Key))
	}
	// Layer 1 for the bare task keeps the template verbatim too.
	cs = e.commentsOn(t, bare2.Key)
	var mention2 *model.Comment
	for i := range cs {
		if cs[i].Author == "dispatcher" {
			mention2 = &cs[i]
		}
	}
	if mention2 == nil || mention2.Body != template(bare2.Key) || mention2.At == nil || *mention2.At != "hermes" {
		t.Fatalf("bare2 layer-1 mention = %+v, want the exact template @hermes", mention2)
	}

	cancel()
	<-done
	st.Close()
}
