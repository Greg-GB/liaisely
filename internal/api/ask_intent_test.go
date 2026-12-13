// SPDX-License-Identifier: AGPL-3.0-only

// ask_intent_test.go — the deterministic intent layer on the ask route
// (M13, LIA-314). The law under test: a matched question runs the
// underlying read call directly — no LLM needed (these tests run with
// LLM_BASE_URL unset), no state, no events; the E5 pins hold underneath
// (unknown board 404s before matching; no-match + unconfigured is the
// 404 "ask is unavailable" envelope; empty q keeps its probe behavior);
// a malformed key matches no rule; a nonexistent key gets the
// underlying call's named error; an actor-scoped intent without an
// actor is a named 400.
package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// askIntentEnv boots the route test env with LLM_BASE_URL unset: the
// intent layer must stand alone (the E5 LLM path is the fall-through,
// not a dependency).
func askIntentEnv(t *testing.T) *itEnv {
	t.Helper()
	t.Setenv("LLM_BASE_URL", "")
	return newItEnv(t)
}

// askGet runs one ask GET and returns (status, body).
func askGet(t *testing.T, e *itEnv, agent, q string) (int, []byte) {
	t.Helper()
	return e.do(t, "GET",
		"/api/v1/boards/askb/ask?q="+url.QueryEscape(q), itHeaders(agent), nil)
}

// askOK decodes a 200 ask answer into the AskResult.
func askOK(t *testing.T, e *itEnv, agent, q string) model.AskResult {
	t.Helper()
	st, data := askGet(t, e, agent, q)
	if st != http.StatusOK {
		t.Fatalf("ask %q: %d %s", q, st, data)
	}
	var res model.AskResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("ask %q body: %v\n%s", q, err, data)
	}
	return res
}

// seedAskBoard builds one board (key askb, default prefix LIA) with one
// row per interesting class: a blocked row, a ready row, a review row
// (reviewer alice, held by the house agent), and a row bob holds (the
// myqueue actor's queue).
func seedAskBoard(t *testing.T, e *itEnv) (ready, blocked, review, held string) {
	t.Helper()
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "ask intents", "key": "askb"}))
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}
	create := func(body map[string]any) string {
		t.Helper()
		st, data := e.do(t, "POST", "/api/v1/boards/askb/tasks", itHeaders(itAgent),
			jsonBody(t, body))
		if st != http.StatusCreated {
			t.Fatalf("create task %v: %d %s", body, st, data)
		}
		var tk struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(data, &tk); err != nil || tk.Key == "" {
			t.Fatalf("task key: %v\n%s", err, data)
		}
		return tk.Key
	}
	patch := func(agent, key, body string) int {
		t.Helper()
		st, data := e.do(t, "PATCH", "/api/v1/boards/askb/tasks/"+key,
			itHeaders(agent), []byte(body))
		var v struct {
			Version int `json:"version"`
		}
		if st != http.StatusOK || json.Unmarshal(data, &v) != nil {
			t.Fatalf("patch %s %s: %d %s", key, body, st, data)
		}
		return v.Version
	}
	claim := func(agent, key string) int {
		t.Helper()
		st, data := e.do(t, "POST", "/api/v1/boards/askb/tasks/"+key+"/claim",
			itHeaders(agent), nil)
		if st != http.StatusOK {
			t.Fatalf("claim %s: %d %s", key, st, data)
		}
		var w struct {
			Task struct {
				Version int `json:"version"`
			} `json:"task"`
		}
		if err := json.Unmarshal(data, &w); err != nil {
			t.Fatalf("claim %s: %v\n%s", key, err, data)
		}
		return w.Task.Version
	}

	// The blocked row.
	blocked = create(map[string]any{"title": "blocked row"})
	v := patch(itAgent, blocked, `{"status":"ready","version":1}`)
	patch(itAgent, blocked, fmt.Sprintf(
		`{"status":"blocked","note":"needs a human","version":%d}`, v))

	// The ready row.
	ready = create(map[string]any{"title": "ready row", "status": "ready"})

	// The review row (claim, then move to review by the holder).
	review = create(map[string]any{"title": "review row", "reviewer": "alice"})
	patch(itAgent, review, `{"status":"ready","version":1}`)
	v = claim(itAgent, review)
	patch(itAgent, review, fmt.Sprintf(`{"status":"review","version":%d}`, v))

	// Bob's held row (to make myqueue unambiguous, only bob holds it).
	held = create(map[string]any{"title": "held row"})
	patch(itAgent, held, `{"status":"ready","version":1}`)
	claim("bob", held)
	return ready, blocked, review, held
}

// eventsSeq is the activity log's durable position (the no-new-events
// pin reads it before and after the asks).
func eventsSeq(t *testing.T, e *itEnv) int64 {
	t.Helper()
	st, data := e.do(t, "GET", "/api/v1/events?board=askb&timeout=0",
		itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("events: %d %s", st, data)
	}
	var page model.EventsPage
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("events body: %v\n%s", err, data)
	}
	return page.LastSeq
}

// TestAskIntent_RulePathNoLLM — every v1 intent answers without an LLM:
// the rule runs the underlying read call and the answer carries the
// accepted translation (intent/call/args) plus the rows, and the
// activity log is untouched.
func TestAskIntent_RulePathNoLLM(t *testing.T) {
	e := askIntentEnv(t)
	ready, blocked, review, held := seedAskBoard(t, e)

	before := eventsSeq(t, e)

	res := askOK(t, e, itAgent, `what's blocked`)
	if res.Intent != "blocked" || res.Call != "list" || res.Args["status"] != "blocked" {
		t.Errorf("translation = %s/%s %v, want blocked/list status=blocked",
			res.Intent, res.Call, res.Args)
	}
	if res.Query != nil {
		t.Errorf("a rule answer carries the intent fields, not the LLM query: %+v", res.Query)
	}
	if len(res.Items) != 1 || res.Items[0]["key"] != blocked {
		t.Errorf("items = %v, want the one blocked row %s", res.Items, blocked)
	}
	if res.Result == nil {
		t.Error("result is nil")
	}

	res = askOK(t, e, itAgent, `what's ready`)
	if res.Intent != "ready" || len(res.Items) != 1 || res.Items[0]["key"] != ready {
		t.Errorf("ready intent: %s items=%v", res.Intent, res.Items)
	}

	res = askOK(t, e, itAgent, `who's alive`)
	if res.Intent != "alive" || res.Call != "who" {
		t.Errorf("alive intent = %s/%s", res.Intent, res.Call)
	}
	var agents []map[string]any
	if b, _ := json.Marshal(res.Result); json.Unmarshal(b, &agents) != nil || len(agents) == 0 {
		t.Errorf("alive result = %v, want a non-empty roster", res.Result)
	}

	res = askOK(t, e, itAgent, "status of "+review)
	if res.Intent != "status-of-key" || res.Call != "get" || res.Args["key"] != review {
		t.Errorf("status intent = %s/%s %v", res.Intent, res.Call, res.Args)
	}
	var stt model.TaskState
	if b, _ := json.Marshal(res.Result); json.Unmarshal(b, &stt) != nil || stt.Task.Key != review {
		t.Errorf("status result = %v, want task %s", res.Result, review)
	}

	res = askOK(t, e, itAgent, `what's in review`)
	if res.Intent != "review" || len(res.Items) != 1 || res.Items[0]["key"] != review {
		t.Errorf("review intent: %s items=%v", res.Intent, res.Items)
	}

	res = askOK(t, e, "bob", `what's in my queue`)
	if res.Intent != "myqueue" || res.Args["assignee"] != "bob" {
		t.Errorf("myqueue intent = %s %v", res.Intent, res.Args)
	}
	if len(res.Items) != 1 || res.Items[0]["key"] != held {
		t.Errorf("myqueue items = %v, want bob's held row %s", res.Items, held)
	}

	res = askOK(t, e, "alice", `what needs my attention`)
	if res.Intent != "attention" || res.Call != "attention" || res.Args["actor"] != "alice" {
		t.Errorf("attention intent = %s/%s %v", res.Intent, res.Call, res.Args)
	}
	var entries []map[string]any
	if b, _ := json.Marshal(res.Result); json.Unmarshal(b, &entries) != nil {
		t.Errorf("attention result is not a list: %v", res.Result)
	}
	found := false
	for _, en := range entries {
		if en["key"] == review {
			found = true
		}
	}
	if !found {
		t.Errorf("attention entries = %v, want the review row %s (review-gate)",
			entries, review)
	}

	// No new events: an ask adds no state and emits nothing.
	if after := eventsSeq(t, e); after != before {
		t.Errorf("ask changed the activity log: last_seq %d -> %d", before, after)
	}
}

// TestAskIntent_NamedError — a well-formed key that does not exist
// matches the rule; the underlying call's named error passes through.
func TestAskIntent_NamedError(t *testing.T) {
	e := askIntentEnv(t)
	seedAskBoard(t, e)
	st, data := askGet(t, e, itAgent, "status of LIA-999")
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)
	if !strings.Contains(string(data), "LIA-999") {
		t.Errorf("the named error must name the key: %s", data)
	}
}

// TestAskIntent_NoMatchFallback — the fail-closed side at the wire: a
// malformed key matches no rule, and with no LLM configured the answer
// is the E5 absent-surface envelope (the CLI turns that into the verb
// list). The E5 pins hold: the probe question and the empty-q probe.
func TestAskIntent_NoMatchFallback(t *testing.T) {
	e := askIntentEnv(t)
	seedAskBoard(t, e)

	// Malformed key: the rule's capture validation fails → no match.
	st, data := askGet(t, e, itAgent, "status of LIA-x")
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)
	if !strings.Contains(string(data), "ask is unavailable") {
		t.Errorf("no-match + unconfigured must be the absent-surface 404: %s", data)
	}

	// A non-intent question (the E5 pin question): same fall-through.
	st, data = askGet(t, e, itAgent, "ready tasks")
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)
	if !strings.Contains(string(data), "ask is unavailable") {
		t.Errorf("no-match + unconfigured must be the absent-surface 404: %s", data)
	}

	// The probe: empty q on an unconfigured server stays a 404 (the
	// board page hides its box).
	st, data = askGet(t, e, itAgent, "")
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)

	// Unknown board: resolution fails before any matching.
	st, data = e.do(t, "GET", "/api/v1/boards/nope/ask?q=what%27s+blocked",
		itHeaders(itAgent), nil)
	wantEnv(t, st, data, http.StatusNotFound, model.CodeNotFound)
}

// TestAskIntent_ActorRefusal — the actor-scoped intents without an
// actor identity: a named 400 (the question was good; the identity is
// the missing piece).
func TestAskIntent_ActorRefusal(t *testing.T) {
	e := askIntentEnv(t)
	seedAskBoard(t, e)
	for _, q := range []string{`what's in my queue`, `what needs my attention`} {
		st, data := askGet(t, e, "", q)
		wantEnv(t, st, data, http.StatusBadRequest, model.CodeBadRequest)
		if !strings.Contains(string(data), "actor") {
			t.Errorf("refusal %q must name the actor requirement: %s", q, data)
		}
	}
}
