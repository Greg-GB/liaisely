// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// triage_test.go — T1 triage (plan M7 §4.2, D1): the ranking core, the
// advisory-only invariants (no mention, no delivery row, task row
// byte-identical), idempotency, the TriageOff gate, the terminal skip,
// and the LLM rationale surface.
package dispatcher

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// ---- the ranking core (pure) ---------------------------------------------------

func namesOf(agents []model.Agent) []string {
	out := make([]string, len(agents))
	for i, a := range agents {
		out[i] = a.Name
	}
	return out
}

// |caps ∩ labels| descending, score-0 last, ties rotated by the pointer.
func TestRankCandidates_ScoreDescendingZeroLast(t *testing.T) {
	agents := []model.Agent{
		agentCaps("a1", true, nil, "go", "verify"), // score 2
		agentCaps("a2", true, nil, "go"),           // score 1
		agentCaps("a3", true, nil, "verify"),       // score 1
		agent("a4", true, nil),                     // score 0
		agent("a5", true, nil),                     // score 0
	}
	got := namesOf(rankCandidates([]string{"go", "verify"}, agents, 0))
	want := []string{"a1", "a2", "a3", "a4", "a5"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ptr 0: got %v, want %v", got, want)
	}
	// pointer 1 rotates BOTH tie groups (score-1 and score-0).
	got = namesOf(rankCandidates([]string{"go", "verify"}, agents, 1))
	want = []string{"a1", "a3", "a2", "a5", "a4"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ptr 1: got %v, want %v", got, want)
	}
}

func TestRankCandidates_TieRotatesByPointer(t *testing.T) {
	agents := []model.Agent{
		agentCaps("a1", true, nil, "go"),
		agentCaps("a2", true, nil, "go"),
	}
	if got := namesOf(rankCandidates([]string{"go"}, agents, 0)); !reflect.DeepEqual(got, []string{"a1", "a2"}) {
		t.Fatalf("ptr 0: %v", got)
	}
	if got := namesOf(rankCandidates([]string{"go"}, agents, 1)); !reflect.DeepEqual(got, []string{"a2", "a1"}) {
		t.Fatalf("ptr 1: %v", got)
	}
	// a large pointer wraps.
	if got := namesOf(rankCandidates([]string{"go"}, agents, 5)); !reflect.DeepEqual(got, []string{"a2", "a1"}) {
		t.Fatalf("ptr 5: %v", got)
	}
}

func TestRankCandidates_ExcludesDispatcher(t *testing.T) {
	agents := []model.Agent{
		agentCaps(Identity, true, nil, "go"), // perfect fit — still excluded
		agentCaps("hermes", true, nil, "go"),
	}
	got := rankCandidates([]string{"go"}, agents, 0)
	if len(got) != 1 || got[0].Name != "hermes" {
		t.Fatalf("ranked = %+v, want only hermes (the dispatcher does no work)", got)
	}
}

// Advice is about capability fit: liveness is deliberately NOT filtered
// (a registered agent that has not woken yet may be the right owner).
func TestRankCandidates_LivenessNotFiltered(t *testing.T) {
	agents := []model.Agent{
		agentCaps("dead", false, nil, "go"),
		agentCaps("alive", true, nil, "go"),
	}
	got := rankCandidates([]string{"go"}, agents, 0)
	if len(got) != 2 {
		t.Fatalf("ranked = %+v, want both agents (liveness not filtered)", got)
	}
}

func TestRankCandidates_RosterIsOnlyDispatcher(t *testing.T) {
	if got := rankCandidates([]string{"go"}, []model.Agent{agent(Identity, true, nil)}, 0); got != nil {
		t.Fatalf("ranked = %+v, want nil (nothing to suggest)", got)
	}
	if got := rankCandidates([]string{"go"}, nil, 0); got != nil {
		t.Fatalf("ranked = %+v, want nil (empty roster)", got)
	}
}

// Everyone score-0: one tie group, still, rotated, no "match" anywhere.
func TestRankCandidates_AllZeroStillRanks(t *testing.T) {
	agents := []model.Agent{agent("b", true, nil), agent("a", true, nil)}
	if got := namesOf(rankCandidates([]string{"go"}, agents, 0)); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("ptr 0: %v", got)
	}
	if got := namesOf(rankCandidates([]string{"go"}, agents, 1)); !reflect.DeepEqual(got, []string{"b", "a"}) {
		t.Fatalf("ptr 1: %v", got)
	}
}

// ---- T1 over the harness ---------------------------------------------------------

// T1 fires on task-created: one advisory comment — no mention (At is
// nil), no delivery-log row (the rate caps must stay clean), no pending
// mention, and the task row byte-identical.
func TestT1_CreatePostsAdvisory(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.setAgents(
		agentCaps("hermes", true, nil, "go", "verify"),
		agentCaps("opencode", true, nil, "go"),
		agent("tri", true, nil),
	)
	before := *h.fb.AddTaskLabelled("LIA-1", "in_progress", "", "", []string{"go", "verify"})

	h.deliver(h.fb.EmitCreated("LIA-1", "LIA-1", 2))

	comments := h.fb.dispatchComments("LIA-1")
	if len(comments) != 1 {
		t.Fatalf("dispatcher comments = %d, want 1: %+v", len(comments), comments)
	}
	c := comments[0]
	if c.At != nil {
		t.Fatalf("triage comment must carry no mention (At), got @%s", *c.At)
	}
	want := "[liaisely:triage] LIA-1: suggested assignees (advisory, not an assignment): " +
		"1) hermes (caps: go,verify) 2) opencode (caps: go) · no capability match: tri"
	if c.Body != want {
		t.Fatalf("body = %q, want %q", c.Body, want)
	}
	// task row byte-identical (AddComment touches no task column).
	if after := h.fb.tasks["LIA-1"]; !reflect.DeepEqual(before, after) {
		t.Fatalf("task row changed by triage: %+v → %+v", before, after)
	}
	// no delivery-log row at all (advisory must not count toward caps).
	all, err := h.st.ListDeliveries(context.Background(), 0)
	if err != nil {
		t.Fatalf("list deliveries: %v", err)
	}
	if len(all) != 0 {
		t.Fatalf("delivery rows = %+v, want none (triage posts no delivery row)", all)
	}
	// no R5 tracking.
	pend, err := h.st.ListPending(context.Background())
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	if len(pend) != 0 {
		t.Fatalf("pending = %+v, want none", pend)
	}
}

// T1 fires on a relabel (task-patched with fields.labels); a
// priority-only patch does NOT re-triage.
func TestT1_RelaabelFiresNonlabelPatchDoesNot(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.setAgents(
		agentCaps("hermes", true, nil, "verify"),
		agent("opencode", true, nil),
	)
	h.fb.AddTaskLabelled("LIA-1", "in_progress", "", "", []string{"go"})
	h.deliver(h.fb.EmitCreated("LIA-1", "LIA-1", 2)) // first triage: nobody fits

	if got := h.fb.dispatchComments("LIA-1"); len(got) != 1 || !strings.Contains(got[0].Body, "no capability match: hermes, opencode") {
		t.Fatalf("create triage = %+v, want the all-no-match body", got)
	}
	// priority-only patch: no re-triage.
	h.deliver(h.fb.EmitPatched("LIA-1", map[string]any{"priority": 1}))
	if got := len(h.fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("comments = %d, want 1 (a priority patch is not a relabel)", got)
	}
	// relabel to the hermes cap: a second triage, ranked against the
	// NEW set.
	h.fb.SetLabels("LIA-1", []string{"verify"})
	h.deliver(h.fb.EmitPatched("LIA-1", map[string]any{"labels": []any{"verify"}}))
	got := h.fb.dispatchComments("LIA-1")
	if len(got) != 2 {
		t.Fatalf("comments = %d, want 2 (one per triggering event)", len(got))
	}
	want := "[liaisely:triage] LIA-1: suggested assignees (advisory, not an assignment): " +
		"1) hermes (caps: verify) · no capability match: opencode"
	if got[1].Body != want {
		t.Fatalf("relabel triage = %q, want %q", got[1].Body, want)
	}
}

// Idempotent per event seq: a replayed created event fires once.
func TestT1_ReplayFiresOnce(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.setAgents(agentCaps("hermes", true, nil, "go"))
	h.fb.AddTaskLabelled("LIA-1", "in_progress", "", "", []string{"go"})
	ev := h.fb.EmitCreated("LIA-1", "LIA-1", 2)
	h.deliver(ev)
	h.deliver(ev) // replay
	if got := len(h.fb.dispatchComments("LIA-1")); got != 1 {
		t.Fatalf("comments = %d, want 1 (replay must not double-fire)", got)
	}
}

// "builtin off ⇒ no comment": TriageOff disables T1 entirely (and marks
// nothing, so a later re-enable would still fire — the gate is per-fire).
func TestT1_TriageOffNoComment(t *testing.T) {
	h := newHarness(t, Config{Triage: TriageOff})
	h.fb.setAgents(agentCaps("hermes", true, nil, "go"))
	h.fb.AddTaskLabelled("LIA-1", "in_progress", "", "", []string{"go"})
	h.deliver(h.fb.EmitCreated("LIA-1", "LIA-1", 2))
	h.fb.SetLabels("LIA-1", []string{"verify"})
	h.deliver(h.fb.EmitPatched("LIA-1", map[string]any{"labels": []any{"verify"}}))
	if got := len(h.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("comments = %d, want 0 (triage off): %+v", got, h.fb.dispatchComments("LIA-1"))
	}
	if done, _ := h.st.Triaged(context.Background(), "d1", "LIA-1", 1); done {
		t.Fatalf("triage-off must mark nothing")
	}
}

// Terminal tasks: no triage (created in done, or relabelled while done).
func TestT1_TerminalSkipped(t *testing.T) {
	h := newHarness(t, Config{})
	h.fb.setAgents(agentCaps("hermes", true, nil, "go"))
	h.fb.AddTaskLabelled("LIA-1", "done", "", "", []string{"go"}) // RoleEnd in W1Default
	h.deliver(h.fb.EmitCreated("LIA-1", "LIA-1", 2))
	if got := len(h.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("terminal task got a triage comment: %+v", h.fb.dispatchComments("LIA-1"))
	}
	h.fb.SetLabels("LIA-1", []string{"verify"})
	h.deliver(h.fb.EmitPatched("LIA-1", map[string]any{"labels": []any{"verify"}}))
	if got := len(h.fb.dispatchComments("LIA-1")); got != 0 {
		t.Fatalf("relabel of a terminal task got a triage comment: %+v", h.fb.dispatchComments("LIA-1"))
	}
}

// The RR pointer is READ-ONLY: two triages over the same tie keep the
// same top; only an R4 pick advances the pointer and rotates the next
// triage.
func TestT1_RRPointerReadOnly(t *testing.T) {
	h := newHarness(t, Config{AgentCap: 10, AgentCapWindow: time.Minute})
	h.fb.setAgents(
		agentCaps("a1", true, nil, "go"),
		agentCaps("a2", true, nil, "go"),
	)
	for _, key := range []string{"LIA-1", "LIA-2"} {
		h.fb.AddTaskLabelled(key, "in_progress", "", "", []string{"go"})
		h.deliver(h.fb.EmitCreated(key, key, 2))
	}
	c1 := h.fb.dispatchComments("LIA-1")
	c2 := h.fb.dispatchComments("LIA-2")
	if len(c1) != 1 || len(c2) != 1 {
		t.Fatalf("comments: LIA-1=%+v LIA-2=%+v, want one each", c1, c2)
	}
	if !strings.Contains(c1[0].Body, "1) a1") || !strings.Contains(c2[0].Body, "1) a1") {
		t.Fatalf("triage must not advance the pointer:\n%q\n%q", c1[0].Body, c2[0].Body)
	}
	// an R4 pick advances the pointer; the next triage rotates.
	h.deliver(h.fb.Move("LIA-1", "ready"))
	h.fb.AddTaskLabelled("LIA-3", "in_progress", "", "", []string{"go"})
	h.deliver(h.fb.EmitCreated("LIA-3", "LIA-3", 2))
	c3 := h.fb.dispatchComments("LIA-3")
	if len(c3) != 1 || !strings.Contains(c3[0].Body, "1) a2") {
		t.Fatalf("post-R4 triage should rotate to a2: %+v", c3)
	}
}

// ---- the LLM surface -------------------------------------------------------------

// LLM unset: zero LLM calls, deterministic body stands (no rationale).
func TestT1_LLMUnsetNoRationale(t *testing.T) {
	h := newHarness(t, Config{}) // no LLMBaseURL
	h.fb.setAgents(agentCaps("hermes", true, nil, "go"))
	h.fb.AddTaskLabelled("LIA-1", "in_progress", "", "", []string{"go"})
	h.deliver(h.fb.EmitCreated("LIA-1", "LIA-1", 2))
	c := h.fb.dispatchComments("LIA-1")
	if len(c) != 1 {
		t.Fatalf("comments = %d, want 1", len(c))
	}
	if strings.Contains(c[0].Body, "rationale") {
		t.Fatalf("body carries a rationale with no LLM configured: %q", c[0].Body)
	}
}

// LLM set: the rationale is appended; the deterministic list still
// leads (the LLM explains, never decides).
func TestT1_LLMRationaleAppended(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"hermes fits best —\nit holds the verify cap."}}]}`)
	}))
	defer srv.Close()

	h := newHarness(t, Config{LLMBaseURL: srv.URL, LLMModel: "test-model"})
	h.fb.setAgents(
		agentCaps("hermes", true, nil, "verify"),
		agent("opencode", true, nil),
	)
	h.fb.AddTaskLabelled("LIA-1", "in_progress", "", "", []string{"verify"})
	h.deliver(h.fb.EmitCreated("LIA-1", "LIA-1", 2))

	c := h.fb.dispatchComments("LIA-1")
	if len(c) != 1 {
		t.Fatalf("comments = %d, want 1", len(c))
	}
	const want = "[liaisely:triage] LIA-1: suggested assignees (advisory, not an assignment): " +
		"1) hermes (caps: verify) · no capability match: opencode · " +
		"rationale: hermes fits best — it holds the verify cap."
	if c[0].Body != want {
		t.Fatalf("body = %q, want %q", c[0].Body, want)
	}
}

// LLM down: the deterministic comment stands; the failure is logged,
// never fatal, never a lost advisory.
func TestT1_LLMDownDeterministicStands(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	url := srv.URL
	srv.Close()

	h := newHarness(t, Config{LLMBaseURL: url, LLMModel: "m"})
	h.fb.setAgents(agentCaps("hermes", true, nil, "go"))
	h.fb.AddTaskLabelled("LIA-1", "in_progress", "", "", []string{"go"})
	h.deliver(h.fb.EmitCreated("LIA-1", "LIA-1", 2))

	c := h.fb.dispatchComments("LIA-1")
	if len(c) != 1 {
		t.Fatalf("comments = %d, want 1 (an LLM failure must not lose the advisory)", len(c))
	}
	if strings.Contains(c[0].Body, "rationale") {
		t.Fatalf("body carries a rationale from a down LLM: %q", c[0].Body)
	}
	if !strings.Contains(c[0].Body, "1) hermes (caps: go)") {
		t.Fatalf("deterministic list missing: %q", c[0].Body)
	}
}
