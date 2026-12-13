// SPDX-License-Identifier: AGPL-3.0-only

// query_test.go — the E5 parse-and-execute gate (plan M8 §5 D3,
// LIA-22): the LLM's translation is untrusted input. Valid minimal JSON
// runs; every malformed shape is REJECTED (no execution, no panic), and
// the happy path returns the executor's exact rows.
package query

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/llm"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// llmFake serves one canned OpenAI chat completion and records the calls.
type llmFake struct {
	ts      *httptest.Server
	content string
	calls   int
}

func newLLMFake(t *testing.T, content string) *llmFake {
	t.Helper()
	f := &llmFake{content: content}
	f.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("unexpected LLM path %q", r.URL.Path)
		}
		f.calls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": f.content}}},
		})
	}))
	t.Cleanup(f.ts.Close)
	return f
}

func (f *llmFake) client() *llm.Client {
	return llm.New(f.ts.URL, "test-model", 5*time.Second)
}

func parseCases(t *testing.T) []struct {
	name    string
	raw     string
	wantErr string // empty = must parse
} {
	t.Helper()
	return []struct {
		name    string
		raw     string
		wantErr string
	}{
		{"valid minimal", `{"filter":{"status":"ready"}}`, ""},
		{"valid with order and limit", `{"filter":{"status":"ready"},"order":{"field":"created_at","dir":"asc"},"limit":5}`, ""},
		{"unknown status", `{"filter":{"status":"nope"}}`, "status"},
		{"unknown filter key", `{"filter":{"status":"ready","bogus":1}}`, "unknown field"},
		{"top-level unknown key", `{"filter":{},"bogus":1}`, "unknown field"},
		{"unknown projection field", `{"projection":["bogus"]}`, "projection"},
		{"unknown order field", `{"order":{"field":"bogus","dir":"asc"}}`, "order field"},
		{"bad order dir", `{"order":{"field":"key","dir":"sideways"}}`, "order dir"},
		{"limit zero", `{"limit":0}`, "limit"},
		{"limit above bound", `{"limit":201}`, "limit"},
		{"priority range inverted", `{"filter":{"priority_min":5,"priority_max":1}}`, "priority_min"},
		{"fences stripped", "```json\n{\"filter\":{\"status\":\"ready\"}}\n```", ""},
		{"fences stripped no language", "```\n{\"limit\":10}\n```", ""},
		{"non-json prose", `the answer is ready tasks`, "malformed query JSON"},
		{"empty object runs everything", `{}`, ""},
	}
}

func TestParse_RejectsMalformedTranslations(t *testing.T) {
	wf := &model.W1Default
	for _, tc := range parseCases(t) {
		_, err := Parse([]byte(tc.raw), wf)
		if tc.wantErr == "" {
			if err != nil {
				t.Errorf("%s: want ok, got %v", tc.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: want rejection (%q), got ok — a parse failure must never execute", tc.name, tc.wantErr)
			continue
		}
		if !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: error %q does not name the fault (%q)", tc.name, err.Error(), tc.wantErr)
		}
	}
}

// Ask on a real fixture board: nil client, empty question, malformed
// translations (rejected before any execution), and the happy path.
func askAskDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "ask.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	wf, err := json.Marshal(model.W1Default)
	if err != nil {
		t.Fatalf("marshal workflow: %v", err)
	}
	ctx := context.Background()
	must := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	now := "2026-11-01T00:00:00Z"
	must(`INSERT INTO boards (key, name, key_prefix, workflow_json, created_at)
		VALUES ('t', 't', 'T', ?, ?)`, wf, now)
	must(`INSERT INTO tasks (board, key, title, status, priority, assignee, created_by, updated_by, created_at, updated_at)
		VALUES ('t', 'T-1', 'a', 'ready', 3, 'hermes', 'tester', 'tester', ?, ?)`, now, now)
	must(`INSERT INTO tasks (board, key, title, status, priority, assignee, created_by, updated_by, created_at, updated_at)
		VALUES ('t', 'T-2', 'b', 'ready', 2, 'opencode', 'tester', 'tester', ?, ?)`, now, now)
	must(`INSERT INTO tasks (board, key, title, status, priority, assignee, created_by, updated_by, created_at, updated_at)
		VALUES ('t', 'T-3', 'c', 'done', 1, '', 'tester', 'tester', ?, ?)`, now, now)
	return db
}

func TestAsk_Gates(t *testing.T) {
	db := askAskDB(t)
	ctx := context.Background()

	// No LLM client: the surface is absent, not broken.
	_, err := Ask(ctx, db, "t", nil, "ready tasks")
	if !strings.Contains(err.Error(), "no LLM endpoint configured") {
		t.Errorf("nil client: %v", err)
	}

	fake := newLLMFake(t, `{"filter":{"status":"ready"}}`)
	client := fake.client()

	// Empty question: rejected before the LLM is ever called.
	_, err = Ask(ctx, db, "t", client, "")
	if err == nil || !strings.Contains(err.Error(), "question") {
		t.Errorf("empty question: %v", err)
	}
	if fake.calls != 0 {
		t.Errorf("empty question must not call the LLM (calls=%d)", fake.calls)
	}

	// Prose back: rejected, nothing executed.
	fake.content = "here are the ready tasks"
	_, err = Ask(ctx, db, "t", client, "ready tasks")
	if err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Errorf("prose translation: %v", err)
	}

	// A translation with an unknown field: rejected (fail-closed).
	fake.content = `{"filter":{"status":"ready","bogus":1}}`
	_, err = Ask(ctx, db, "t", client, "ready tasks")
	if err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Errorf("unknown field translation: %v", err)
	}

	// Unknown status from the LLM: rejected.
	fake.content = `{"filter":{"status":"nope"}}`
	_, err = Ask(ctx, db, "t", client, "ready tasks")
	if err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Errorf("unknown status translation: %v", err)
	}
}

// The happy path: canned translation, real board, exact rows back.
func TestAsk_HappyPath(t *testing.T) {
	db := askAskDB(t)
	fake := newLLMFake(t, `{"filter":{"status":"ready"},"order":{"field":"key","dir":"asc"},"limit":10}`)
	res, err := Ask(context.Background(), db, "t", fake.client(), "ready tasks")
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if fake.calls != 1 {
		t.Fatalf("LLM called %d times, want 1", fake.calls)
	}
	if res.Question != "ready tasks" {
		t.Errorf("question = %q", res.Question)
	}
	if res.Query == nil || res.Query.Filter.Status != "ready" {
		t.Errorf("echoed query = %+v", res.Query)
	}
	if len(res.Items) != 2 {
		t.Fatalf("items = %d, want 2: %+v", len(res.Items), res.Items)
	}
	// The projection (all fields by default) carries the row key.
	if res.Items[0]["key"] != "T-1" || res.Items[1]["key"] != "T-2" {
		t.Errorf("rows = %+v", res.Items)
	}
}

// The prompt carries the translation contract: the exact schema, the
// board's live vocabulary, and the single-JSON-object rule — asserted so
// a silent grammar drift cannot land unreviewed.
func TestPrompt_Contract(t *testing.T) {
	db := askAskDB(t)
	sys, user := Prompt(context.Background(), db, "t", &model.W1Default, "ready tasks")
	if user != "ready tasks" {
		t.Errorf("user message = %q, the question itself", user)
	}
	for _, want := range []string{
		`"filter"`, `"status"`, `"assignee"`, `"reviewer"`, `"label"`, `"parent"`,
		`"priority_min"`, `"priority_max"`, `"projection"`, `"order"`, `"limit"`,
		"ONLY the JSON object",
		"MUST be one of: backlog, ready, in_progress, review, done, blocked, cancelled",
		"default order (priority desc, then creation order)",
		"agents on this board: hermes, opencode",
	} {
		if !strings.Contains(sys, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

// ParseFields — the contract law: a closed vocabulary, fail-closed on
// empty names and unknown fields.
func TestParseFields(t *testing.T) {
	got, err := ParseFields("key, status ,priority")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(got) != 3 || got[0] != "key" || got[1] != "status" || got[2] != "priority" {
		t.Fatalf("parsed = %+v", got)
	}
	if _, err := ParseFields("key,"); err == nil {
		t.Fatal("trailing comma: want an error")
	}
	if _, err := ParseFields("nope"); err == nil {
		t.Fatal("unknown field: want an error")
	}
}

// ProjectTask — the wire task reduced to the named fields, nothing else.
func TestProjectTask(t *testing.T) {
	task := model.Task{ID: 1, Key: "T-1", Board: "b", Title: "t", Status: "ready", Labels: []string{"api"}, Version: 3}
	m, err := ProjectTask(&task, []string{"key", "status", "version"})
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	if len(m) != 3 || m["key"] != "T-1" || m["status"] != "ready" || m["version"] != 3.0 {
		t.Fatalf("projected = %+v", m)
	}
}
