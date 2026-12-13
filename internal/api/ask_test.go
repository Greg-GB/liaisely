// SPDX-License-Identifier: AGPL-3.0-only

// ask_test.go — the E5 ask endpoint at the wire (plan M8 §5 D3, LIA-22
// gate). The distinction the whole feature rests on: UNCONFIGURED is a
// 404 (the surface is absent — the board page hides the box), while a
// configured surface with an EMPTY question is a 400. The probe in
// board.html sends an empty q precisely to tell the two apart.
package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// askLLMFake answers every /chat/completions call with one canned content.
func askLLMFake(t *testing.T, content string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": content}}},
		})
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestAsk_RouteUnconfigured(t *testing.T) {
	t.Setenv("LLM_BASE_URL", "")
	e := newItEnv(t)
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "ask board"}))
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}
	// Surface absent: 404 with a question AND without (the probe case).
	st, data = e.do(t, "GET", "/api/v1/boards/ask-board/ask?q=ready+tasks", itHeaders(itAgent), nil)
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)
	st, data = e.do(t, "GET", "/api/v1/boards/ask-board/ask", itHeaders(itAgent), nil)
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)
}

func TestAsk_RouteConfigured(t *testing.T) {
	fake := askLLMFake(t, `{"filter":{"status":"ready"},"limit":10}`)
	t.Setenv("LLM_BASE_URL", fake.URL)
	e := newItEnv(t)
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "ask board"}))
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}
	// Two ready tasks and one in the default start role (a new task may
	// only be created in the start or ready role — the engine says so).
	mk := func(title, status string) {
		t.Helper()
		st, data := e.do(t, "POST", "/api/v1/boards/ask-board/tasks", itHeaders(itAgent),
			jsonBody(t, map[string]any{"title": title, "status": status}))
		if st != http.StatusCreated {
			t.Fatalf("create %s (%s): %d %s", title, status, st, data)
		}
	}
	mk("A", "ready")
	mk("B", "ready")
	mk("C", "")

	// Configured + empty question: the surface EXISTS, the question does
	// not — 400, never 404 (the probe's discriminator).
	st, data = e.do(t, "GET", "/api/v1/boards/ask-board/ask", itHeaders(itAgent), nil)
	wantEnv(t, st, data, http.StatusBadRequest, model.CodeBadRequest)

	// Valid question: the canned translation runs against real rows.
	st, data = e.do(t, "GET", "/api/v1/boards/ask-board/ask?q=ready+tasks", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("ask: %d %s", st, data)
	}
	var res model.AskResult
	if json.Unmarshal(data, &res) != nil {
		t.Fatalf("ask body: %s", data)
	}
	if res.Question != "ready tasks" {
		t.Errorf("echoed question = %q", res.Question)
	}
	if res.Query == nil || res.Query.Filter.Status != "ready" {
		t.Errorf("echoed query = %+v", res.Query)
	}
	if len(res.Items) != 2 {
		t.Errorf("items = %d, want 2: %s", len(res.Items), data)
	}

	// Unknown board: board resolution fails first, before any LLM call.
	st, data = e.do(t, "GET", "/api/v1/boards/nope/ask?q=x", itHeaders(itAgent), nil)
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)
}
