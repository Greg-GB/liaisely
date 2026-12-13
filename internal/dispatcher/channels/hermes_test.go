// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// hermes_test.go — the Hermes adapter against a fake Hermes API server
// (httptest): the run-start shape (headers + body), the status mapping
// (202+running→queued, complete→delivered, error→channel_down, refusal
// →channel_down), the liveness probe, and the transport-failure path.
package channels

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// ---- fake Hermes API server ------------------------------------------------------

type fakeHermes struct {
	mu        sync.Mutex
	runStatus string // "running" (default) | "complete" | "error"
	postCode  int    // default 202
	postBody  string // default {"run_id":"run_1"}

	// captured
	lastSessionID  string
	lastSessionKey string
	lastInput      string
	runs           int
}

func newFakeHermes() *fakeHermes {
	return &fakeHermes{runStatus: "running", postCode: http.StatusAccepted,
		postBody: `{"run_id":"run_1"}`}
}

func (f *fakeHermes) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/runs", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.lastSessionID = r.Header.Get("X-Hermes-Session-Id")
		f.lastSessionKey = r.Header.Get("X-Hermes-Session-Key")
		if len(req.Input) > 0 {
			f.lastInput = req.Input[0].Content
		}
		f.runs++
		if f.postCode != http.StatusAccepted {
			w.WriteHeader(f.postCode)
			fmt.Fprint(w, f.postBody)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, f.postBody)
	})
	mux.HandleFunc("GET /v1/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		status := f.runStatus
		f.mu.Unlock()
		writeJSON(w, map[string]any{"run_id": r.PathValue("id"), "status": status})
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true})
	})
	return mux
}

func newHermesChannel(t *testing.T, ts *httptest.Server) *Hermes {
	t.Helper()
	h, err := NewHermes(HermesConfig{
		URL: ts.URL, SessionID: "ses-hermes-1", SessionKey: "key-1",
	})
	if err != nil {
		t.Fatalf("NewHermes: %v", err)
	}
	return h
}

// ---- tests -----------------------------------------------------------------------

// 202 + still running → queued, with the run id recorded (the
// traceable handle).
func TestHermes_RunningIsQueued(t *testing.T) {
	fake := newFakeHermes()
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	h := newHermesChannel(t, ts)

	res, err := h.Deliver(context.Background(), "hermes", testNotification())
	if err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if res.Status != StatusQueued {
		t.Fatalf("status = %q, want queued; detail %q", res.Status, res.Detail)
	}
	if !containsAll(res.Detail, "run_1", "running") {
		t.Fatalf("detail = %q, want the run id + status", res.Detail)
	}
	// The session pair rides the headers (the API server's contract).
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.lastSessionID != "ses-hermes-1" || fake.lastSessionKey != "key-1" {
		t.Fatalf("session headers = %q/%q, want ses-hermes-1/key-1",
			fake.lastSessionID, fake.lastSessionKey)
	}
}

// A run that completes (immediately) maps to delivered.
func TestHermes_CompleteIsDelivered(t *testing.T) {
	fake := newFakeHermes()
	fake.runStatus = "complete"
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	h := newHermesChannel(t, ts)

	res, err := h.Deliver(context.Background(), "hermes", testNotification())
	if err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if res.Status != StatusDelivered {
		t.Fatalf("status = %q, want delivered; detail %q", res.Status, res.Detail)
	}
}

// A run that errors maps to channel_down.
func TestHermes_ErrorRunIsChannelDown(t *testing.T) {
	fake := newFakeHermes()
	fake.runStatus = "error"
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	h := newHermesChannel(t, ts)

	res, err := h.Deliver(context.Background(), "hermes", testNotification())
	if err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if res.Status != StatusChannelDown {
		t.Fatalf("status = %q, want channel_down; detail %q", res.Status, res.Detail)
	}
}

// A refused run start (non-202) is channel_down — a result, not an error.
func TestHermes_PostRefusedIsChannelDown(t *testing.T) {
	fake := newFakeHermes()
	fake.postCode = http.StatusBadRequest
	fake.postBody = `{"error":"unknown session"}`
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	h := newHermesChannel(t, ts)

	res, err := h.Deliver(context.Background(), "hermes", testNotification())
	if err != nil {
		t.Fatalf("deliver: %v (protocol refusal must not be an error)", err)
	}
	if res.Status != StatusChannelDown {
		t.Fatalf("status = %q, want channel_down", res.Status)
	}
}

// Transport failure IS an error.
func TestHermes_TransportFailureIsError(t *testing.T) {
	fake := newFakeHermes()
	ts := httptest.NewServer(fake.handler())
	h := newHermesChannel(t, ts)
	ts.Close()

	if _, err := h.Deliver(context.Background(), "hermes", testNotification()); err == nil {
		t.Fatalf("deliver after close: want a transport error")
	}
}

// Probe: up while the server answers /health.
func TestHermes_Probe(t *testing.T) {
	fake := newFakeHermes()
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	h := newHermesChannel(t, ts)

	ok, detail := h.Probe(context.Background())
	if !ok {
		t.Fatalf("probe = false, want up (detail %q)", detail)
	}
}

// The run body: the work-loop framing with the layer-1 notice verbatim.
func TestHermes_RunBody(t *testing.T) {
	fake := newFakeHermes()
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	h := newHermesChannel(t, ts)

	body := testNotification().Body
	if _, err := h.Deliver(context.Background(), "hermes", testNotification()); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if !containsAll(fake.lastInput, body, `agent "hermes"`) {
		t.Fatalf("run body missing notice/framing: %q", fake.lastInput)
	}
}
