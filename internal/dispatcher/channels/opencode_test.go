// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// opencode_test.go — the OpenCode adapter against a fake OpenCode HTTP
// service (httptest): payload shapes, status mapping (steer→delivered,
// queue→queued), session discovery/creation idempotency, the location
// pin (finding O3), env provisioning, and the degradation paths
// (protocol refusal → channel_down, transport failure → error).
package channels

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// ---- fake OpenCode service -------------------------------------------------------

type fakeSession struct {
	id       string
	title    string
	metadata map[string]any
	location string
	env      map[string]string
}

type fakeOpenCode struct {
	mu       sync.Mutex
	sessions map[string]*fakeSession
	seq      int

	// knobs
	deliveryMode string // "steer" (default) | "queue"
	promptStatus int    // default 200
	promptBody   string
	basicAuth    string // "user:pass" — when set, all requests require it

	// captured
	lastPromptText     string
	lastPromptMetadata map[string]any
}

func newFakeOpenCode() *fakeOpenCode {
	return &fakeOpenCode{
		sessions:     map[string]*fakeSession{},
		deliveryMode: "steer",
		promptStatus: http.StatusOK,
	}
}

func (f *fakeOpenCode) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var items []map[string]any
		for _, s := range f.sessions {
			items = append(items, map[string]any{
				"id": s.id, "title": s.title, "metadata": s.metadata,
			})
		}
		writeJSON(w, map[string]any{"data": items})
	})
	mux.HandleFunc("POST /api/session", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Title    string         `json:"title"`
			Metadata map[string]any `json:"metadata"`
			Location struct {
				Directory string `json:"directory"`
			} `json:"location"`
			Agent string `json:"agent"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.seq++
		s := &fakeSession{
			id: fmt.Sprintf("ses_fake%d", f.seq), title: req.Title,
			metadata: req.Metadata, location: req.Location.Directory,
		}
		f.sessions[s.id] = s
		writeJSON(w, map[string]any{"data": map[string]any{"id": s.id}})
	})
	mux.HandleFunc("PUT /api/session/{id}/environment", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Variables map[string]string `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		id := r.PathValue("id")
		f.mu.Lock()
		defer f.mu.Unlock()
		s, ok := f.sessions[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		s.env = req.Variables
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/session/{id}/prompt", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req struct {
			Text     string         `json:"text"`
			Metadata map[string]any `json:"metadata"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if _, ok := f.sessions[id]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.lastPromptText = req.Text
		f.lastPromptMetadata = req.Metadata
		if f.promptStatus != http.StatusOK {
			w.WriteHeader(f.promptStatus)
			fmt.Fprint(w, f.promptBody)
			return
		}
		f.seq++
		writeJSON(w, map[string]any{"data": map[string]any{
			"id": fmt.Sprintf("msg_fake%d", f.seq), "sessionID": id,
			"delivery": f.deliveryMode,
		}})
	})
	mux.HandleFunc("GET /api/session/active", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"data": map[string]any{}})
	})
	if f.basicAuth != "" {
		expected := "Basic " + base64.StdEncoding.EncodeToString([]byte(f.basicAuth))
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != expected {
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"_tag":"UnauthorizedError","message":"Authentication required"}`)
				return
			}
			mux.ServeHTTP(w, r)
		})
	}
	return mux
}

func (f *fakeOpenCode) addSession(id, board string) *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := &fakeSession{id: id, title: "liaisely:" + board,
		metadata: map[string]any{"liaisely": map[string]any{"board": board}}}
	f.sessions[id] = s
	return s
}

func (f *fakeOpenCode) deleteSession(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.sessions, id)
}

func (f *fakeOpenCode) sessionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sessions)
}

func (f *fakeOpenCode) firstSession() *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		return s
	}
	return nil
}

func (f *fakeOpenCode) promptText() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastPromptText
}

func (f *fakeOpenCode) promptMetadata() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastPromptMetadata
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// ---- tests -----------------------------------------------------------------------

func newOpenCodeChannel(t *testing.T, ts *httptest.Server) *OpenCode {
	t.Helper()
	oc, err := NewOpenCode(OpenCodeConfig{
		URL:        ts.URL,
		ProjectDir: "/project",
		Env:        map[string]string{"LIAISELY_URL": "http://board", "LIAISELY_AGENT": "a1"},
	})
	if err != nil {
		t.Fatalf("NewOpenCode: %v", err)
	}
	return oc
}

func testNotification() Notification {
	return Notification{Rule: "work-ready", Board: "b1", Task: "LIA-1", Agent: "a1",
		Body: "[liaisely:work-ready] LIA-1 is ready — @a1 it is available to claim."}
}

// Create + deliver: the session is created with the tag, the location
// pin, and the env provisioning; steer maps to delivered; a second
// deliver reuses the discovered session (no second creation).
func TestOpenCode_CreateAndDeliver(t *testing.T) {
	fake := newFakeOpenCode()
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	oc := newOpenCodeChannel(t, ts)
	ctx := context.Background()

	res, err := oc.Deliver(ctx, "a1", testNotification())
	if err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if res.Status != StatusDelivered {
		t.Fatalf("status = %q, want delivered (steer); detail %q", res.Status, res.Detail)
	}
	s := fake.firstSession()
	if s == nil {
		t.Fatalf("no session created")
	}
	if s.title != "liaisely:b1" {
		t.Fatalf("title = %q, want liaisely:b1", s.title)
	}
	lias, _ := s.metadata["liaisely"].(map[string]any)
	if lias == nil || lias["board"] != "b1" {
		t.Fatalf("metadata = %v, want the liaisely board tag", s.metadata)
	}
	if s.location != "/project" {
		t.Fatalf("location = %q, want the pinned /project (finding O3)", s.location)
	}
	if s.env["LIAISELY_URL"] != "http://board" || s.env["LIAISELY_AGENT"] != "a1" {
		t.Fatalf("env = %v, want the provisioned credentials", s.env)
	}
	// Second deliver: the session is cached — no new creation.
	if _, err := oc.Deliver(ctx, "a1", testNotification()); err != nil {
		t.Fatalf("deliver 2: %v", err)
	}
	if got := fake.sessionCount(); got != 1 {
		t.Fatalf("sessions = %d, want 1 (cache reuse)", got)
	}
}

// An existing tagged session (from a previous dispatcher run) is
// discovered, not duplicated; a busy session (queue) maps to queued.
func TestOpenCode_DiscoverExistingAndQueue(t *testing.T) {
	fake := newFakeOpenCode()
	fake.addSession("ses_existing", "b1")
	fake.deliveryMode = "queue"
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	oc := newOpenCodeChannel(t, ts)

	res, err := oc.Deliver(context.Background(), "a1", testNotification())
	if err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if res.Status != StatusQueued {
		t.Fatalf("status = %q, want queued (busy session)", res.Status)
	}
	if !containsAll(res.Detail, "ses_existing", "queue") {
		t.Fatalf("detail = %q, want the discovered session id + delivery", res.Detail)
	}
	if got := fake.sessionCount(); got != 1 {
		t.Fatalf("sessions = %d, want 1 (discovered, not created)", got)
	}
}

// A session deleted out from under the dispatcher is re-resolved: the
// 404 on the prompt triggers discover-or-create and one retry.
func TestOpenCode_RecreatesAfterDeletion(t *testing.T) {
	fake := newFakeOpenCode()
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	oc := newOpenCodeChannel(t, ts)
	ctx := context.Background()

	if _, err := oc.Deliver(ctx, "a1", testNotification()); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	fake.deleteSession(fake.firstSession().id)

	res, err := oc.Deliver(ctx, "a1", testNotification())
	if err != nil {
		t.Fatalf("deliver after deletion: %v", err)
	}
	if res.Status != StatusDelivered {
		t.Fatalf("status = %q, want delivered after recreate", res.Status)
	}
	if got := fake.sessionCount(); got != 1 {
		t.Fatalf("sessions = %d, want 1 (recreated, not duplicated)", got)
	}
}

// A protocol-level refusal (401) is a channel_down RESULT, not an error: the
// dispatcher records the row and moves on.
func TestOpenCode_PromptRefusedIsChannelDown(t *testing.T) {
	fake := newFakeOpenCode()
	fake.addSession("ses_x", "b1")
	fake.promptStatus = http.StatusUnauthorized
	fake.promptBody = `{"error":{"message":"bad token"}}`
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	oc := newOpenCodeChannel(t, ts)

	res, err := oc.Deliver(context.Background(), "a1", testNotification())
	if err != nil {
		t.Fatalf("deliver: %v (protocol refusal must not be an error)", err)
	}
	if res.Status != StatusChannelDown {
		t.Fatalf("status = %q, want channel_down", res.Status)
	}
}

// Transport failure (service down) IS an error: the dispatcher maps it
// to channel_down in the delivery log.
func TestOpenCode_TransportFailureIsError(t *testing.T) {
	fake := newFakeOpenCode()
	ts := httptest.NewServer(fake.handler())
	oc := newOpenCodeChannel(t, ts)
	ts.Close()

	if _, err := oc.Deliver(context.Background(), "a1", testNotification()); err == nil {
		t.Fatalf("deliver after close: want a transport error")
	}
}

// Probe: up while the service answers, down when it does not.
func TestOpenCode_Probe(t *testing.T) {
	fake := newFakeOpenCode()
	ts := httptest.NewServer(fake.handler())
	oc := newOpenCodeChannel(t, ts)
	ctx := context.Background()

	ok, detail := oc.Probe(ctx)
	if !ok {
		t.Fatalf("probe = false, want up (detail %q)", detail)
	}
	ts.Close()
	if ok, _ := oc.Probe(ctx); ok {
		t.Fatalf("probe after close = true, want down")
	}
}

// Basic auth (the `serve --service` deployment, where the `opencode api`
// CLI authenticates automatically — the D0 transcript's "unauthenticated"
// appearance): the adapter must send the user:pass pair, and must fail
// cleanly (channel_down, never a partial success) when it does not.
func TestOpenCode_BasicAuth(t *testing.T) {
	fake := newFakeOpenCode()
	fake.basicAuth = "opencode:1234"
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	ctx := context.Background()

	// Wrong credentials: the session list refuses → Deliver returns an
	// error (mapped to channel_down by the dispatcher), nothing half-done.
	bad, err := NewOpenCode(OpenCodeConfig{URL: ts.URL, BasicUser: "opencode", BasicPass: "wrong"})
	if err != nil {
		t.Fatalf("NewOpenCode: %v", err)
	}
	if _, err := bad.Deliver(ctx, "a1", testNotification()); err == nil {
		t.Fatalf("deliver with wrong creds: want an error")
	}

	// Correct credentials: the whole flow works.
	oc, err := NewOpenCode(OpenCodeConfig{URL: ts.URL, BasicUser: "opencode", BasicPass: "1234"})
	if err != nil {
		t.Fatalf("NewOpenCode: %v", err)
	}
	res, err := oc.Deliver(ctx, "a1", testNotification())
	if err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if res.Status != StatusDelivered {
		t.Fatalf("status = %q, want delivered", res.Status)
	}
	// Probe authenticates too.
	ok, detail := oc.Probe(ctx)
	if !ok {
		t.Fatalf("probe = false, want up (detail %q)", detail)
	}
}

// The prompt text: the layer-1 notice verbatim + the worker framing, and
// the metadata tag {liaisely:{rule,task}} per plan M6 §4.2.
func TestOpenCode_PromptFraming(t *testing.T) {
	fake := newFakeOpenCode()
	fake.addSession("ses_x", "b1")
	ts := httptest.NewServer(fake.handler())
	defer ts.Close()
	oc := newOpenCodeChannel(t, ts)

	body := testNotification().Body
	if _, err := oc.Deliver(context.Background(), "a1", testNotification()); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if !containsAll(fake.promptText(), body, `agent "a1"`, "LIAISELY_URL") {
		t.Fatalf("prompt text missing body/framing: %q", fake.promptText())
	}
	meta := fake.promptMetadata()
	lias, _ := meta["liaisely"].(map[string]any)
	if lias == nil || lias["rule"] != "work-ready" || lias["task"] != "LIA-1" {
		t.Fatalf("prompt metadata = %v, want the liaisely rule/task tag", meta)
	}
}

// containsAll reports whether s contains every substring.
func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		found := false
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
