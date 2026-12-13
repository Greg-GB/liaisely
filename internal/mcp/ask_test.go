// SPDX-License-Identifier: AGPL-3.0-only

// ask_test.go — M13, LIA-314: the ask tool on the MCP face. The real
// stdio binary on a fresh local DB (the process surface is the
// contract, the stdio_test.go precedent). Seeds one row per class
// through the tools (the wire under test), then asks each v1 intent
// and checks the rule answer; pins the fail-closed side: a no-match
// question gets the verb list as a NON-error answer (never a guess),
// an empty question is a named 400, and the E5 pin question
// ("ready tasks") matches no rule.
package mcp_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// TestAskMCP — the v1 intents over the stdio wire.
func TestAskMCP(t *testing.T) {
	cs, _ := newAttMcpSession(t)

	// Seed: a review row (reviewer alice, held by bob) FIRST — it must
	// be the only ready row when bob claims it (board-level claim takes
	// the best ready row, and an agent holds at most one) — then a row
	// alice holds (the myqueue actor; same only-ready-row law), then a
	// blocked row and a ready row.
	review := mcpCreate(t, cs, map[string]any{"title": "review row", "reviewer": "alice"})
	mcpMove(t, cs, review, "ready", nil)
	if res := call(t, cs, "task_claim", map[string]any{"agent": "bob"}); res.IsError {
		t.Fatalf("task_claim: %s", textOf(t, res))
	}
	mcpMove(t, cs, review, "review", map[string]any{"agent": "bob"})

	held := mcpCreate(t, cs, map[string]any{"title": "held row"})
	mcpMove(t, cs, held, "ready", nil)
	if res := call(t, cs, "task_claim", map[string]any{"agent": "alice"}); res.IsError {
		t.Fatalf("task_claim: %s", textOf(t, res))
	}

	blocked := mcpCreate(t, cs, map[string]any{"title": "blocked row"})
	mcpMove(t, cs, blocked, "ready", nil)
	mcpMove(t, cs, blocked, "blocked", map[string]any{"note": "needs a human"})

	ready := mcpCreate(t, cs, map[string]any{"title": "ready row"})
	mcpMove(t, cs, ready, "ready", nil)

	// blocked — the rule runs the list read: the answer carries the
	// accepted translation plus the rows.
	res := call(t, cs, "ask", map[string]any{"question": "what's blocked"})
	if res.IsError {
		t.Fatalf("ask blocked: %s", textOf(t, res))
	}
	var ar model.AskResult
	if err := json.Unmarshal([]byte(textOf(t, res)), &ar); err != nil {
		t.Fatalf("ask blocked: bad body: %v\n%s", err, textOf(t, res))
	}
	if ar.Intent != "blocked" || ar.Call != "list" || ar.Args["status"] != "blocked" {
		t.Errorf("translation = %s/%s %v, want blocked/list status=blocked",
			ar.Intent, ar.Call, ar.Args)
	}
	if len(ar.Items) != 1 || ar.Items[0]["key"] != blocked {
		t.Errorf("blocked items = %v, want the one blocked row %s", ar.Items, blocked)
	}

	// status of <key> — the get read, with the reviewer in the result.
	res = call(t, cs, "ask", map[string]any{"question": "status of " + review})
	if res.IsError {
		t.Fatalf("ask status: %s", textOf(t, res))
	}
	ar = model.AskResult{}
	if err := json.Unmarshal([]byte(textOf(t, res)), &ar); err != nil {
		t.Fatalf("ask status: bad body: %v\n%s", err, textOf(t, res))
	}
	if ar.Intent != "status-of-key" || ar.Call != "get" || ar.Args["key"] != review {
		t.Errorf("status intent = %s/%s %v", ar.Intent, ar.Call, ar.Args)
	}
	if !strings.Contains(textOf(t, res), "alice") {
		t.Errorf("status result must carry the reviewer:\n%s", textOf(t, res))
	}

	// myqueue — agent parameter scopes the actor to alice (the holder).
	res = call(t, cs, "ask", map[string]any{"question": "what's in my queue", "agent": "alice"})
	if res.IsError {
		t.Fatalf("ask myqueue: %s", textOf(t, res))
	}
	ar = model.AskResult{}
	if err := json.Unmarshal([]byte(textOf(t, res)), &ar); err != nil {
		t.Fatalf("ask myqueue: bad body: %v\n%s", err, textOf(t, res))
	}
	if ar.Intent != "myqueue" || ar.Args["assignee"] != "alice" {
		t.Errorf("myqueue intent = %s %v", ar.Intent, ar.Args)
	}
	if len(ar.Items) != 1 || ar.Items[0]["key"] != held {
		t.Errorf("myqueue items = %v, want alice's held row %s", ar.Items, held)
	}

	// attention — the review-gate class for the reviewer.
	res = call(t, cs, "ask", map[string]any{"question": "what needs my attention", "agent": "alice"})
	if res.IsError {
		t.Fatalf("ask attention: %s", textOf(t, res))
	}
	ar = model.AskResult{}
	if err := json.Unmarshal([]byte(textOf(t, res)), &ar); err != nil {
		t.Fatalf("ask attention: bad body: %v\n%s", err, textOf(t, res))
	}
	if ar.Intent != "attention" || ar.Args["actor"] != "alice" {
		t.Errorf("attention intent = %s %v", ar.Intent, ar.Args)
	}
	var entries []model.AttentionEntry
	if b, _ := json.Marshal(ar.Result); json.Unmarshal(b, &entries) != nil {
		t.Fatalf("attention result is not a list: %v", ar.Result)
	}
	found := false
	for _, en := range entries {
		if en.Key == review {
			found = true
		}
	}
	if !found {
		t.Errorf("attention entries = %v, want the review row %s (review-gate)", entries, review)
	}
}

// TestAskMCP_NoMatch — the fail-closed side over the wire: a no-match
// question (the E5 pin question included) gets the verb list as a
// NON-error answer; an empty question is a named 400.
func TestAskMCP_NoMatch(t *testing.T) {
	cs, _ := newAttMcpSession(t)
	mcpCreate(t, cs, map[string]any{"title": "a row"})

	// The E5 pin question: it matches NO rule.
	res := call(t, cs, "ask", map[string]any{"question": "ready tasks"})
	if res.IsError {
		t.Fatalf("no-match must be a NON-error answer: %s", textOf(t, res))
	}
	if !strings.Contains(textOf(t, res), "no intent matched") {
		t.Fatalf("no-match must print the verb list:\n%s", textOf(t, res))
	}
	for _, frag := range []string{`what's blocked`, "who's alive", "status of <KEY>"} {
		if !strings.Contains(textOf(t, res), frag) {
			t.Errorf("verb list missing %q:\n%s", frag, textOf(t, res))
		}
	}

	// Empty question: a named 400.
	res = call(t, cs, "ask", map[string]any{"question": "   "})
	if !res.IsError {
		t.Fatalf("empty question must be a tool error: %s", textOf(t, res))
	}
	if !strings.Contains(textOf(t, res), "BAD_REQUEST") {
		t.Errorf("empty question must be a named 400:\n%s", textOf(t, res))
	}
}
