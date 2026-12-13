// SPDX-License-Identifier: AGPL-3.0-only

// attention_view_test.go — M13, LIA-311: the attention projection on
// the CLI face. The real binary on a local DB (the process surface is
// the contract, the contract_test.go precedent). Seeds one row per
// reason class through the CLI verbs, then asserts the per-actor
// window: the actor-dependent classes need the actor, the
// actor-independent ones (ops-block, merge-gate) stand alone.
package cli_test

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// cliAdd seeds one task through the CLI and returns its key.
func cliAdd(t *testing.T, db, board string, args ...string) string {
	t.Helper()
	full := append([]string{"task", "add", "--db", db, "--board", board}, args...)
	code, stdout, stderr := run(t, nil, full...)
	if code != 0 {
		t.Fatalf("task add: exit %d: %s", code, stderr)
	}
	var task struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(stdout, &task); err != nil || task.Key == "" {
		t.Fatalf("task add: bad stdout: %v\n%s", err, stdout)
	}
	return task.Key
}

// cliMove runs one task move, failing the test on refusal.
func cliMove(t *testing.T, db, board, key, to string, extra ...string) {
	t.Helper()
	args := append([]string{"task", "move", key, "--db", db, "--board", board, "--to", to}, extra...)
	code, _, stderr := run(t, nil, args...)
	if code != 0 {
		t.Fatalf("task move %s -> %s: exit %d: %s", key, to, code, stderr)
	}
}

// TestAttentionCLI — the four reason classes through the CLI verbs,
// per actor and without one.
func TestAttentionCLI(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "att.db")
	board := "att"
	code, out, stderr := run(t, nil, "init", "--db", db, "--board", board)
	if code != 0 {
		t.Fatalf("init: exit %d: %s", code, stderr)
	}

	// 1. review-gate: a review row whose reviewer is the actor (the
	//    submitter claims it first: review is only reachable from the
	//    active role).
	k1 := cliAdd(t, db, board, "--title", "review row", "--reviewer", "alice")
	cliMove(t, db, board, k1, "ready")
	code, _, stderr = run(t, nil, "task", "claim", k1, "--db", db, "--board", board, "--agent", "bob")
	if code != 0 {
		t.Fatalf("task claim: exit %d: %s", code, stderr)
	}
	cliMove(t, db, board, k1, "review", "--agent", "bob")

	// The review row's reviewer is a LIVE reviewer (LIA-702): this test
	// pins the other classes — a dead reviewer would add the
	// review-gate-empty standing mark to the review row (that mark has
	// its own test: TestAttentionGateEmptyMark in internal/logic).
	// A comment as alice gives her the agent row + the board touch
	// (liveness); agent set gives her the role.
	code, _, stderr = run(t, nil, "task", "comment", k1, "--db", db, "--board", board,
		"--agent", "alice", "--body", "ack")
	if code != 0 {
		t.Fatalf("alice comment: exit %d: %s", code, stderr)
	}
	code, _, stderr = run(t, nil, "agent", "set", "alice", "--db", db, "--cap", "coding", "--role", "reviewer")
	if code != 0 {
		t.Fatalf("agent set: exit %d: %s", code, stderr)
	}

	// 2. mention: a ready row @mentioned by someone else.
	k2 := cliAdd(t, db, board, "--title", "mention row")
	cliMove(t, db, board, k2, "ready")
	code, _, stderr = run(t, nil, "task", "comment", k2, "--db", db, "--board", board,
		"--body", "ping", "--at", "alice")
	if code != 0 {
		t.Fatalf("task comment: exit %d: %s", code, stderr)
	}

	// 3. ops-block: a blocked row with the [ops] label.
	k3 := cliAdd(t, db, board, "--title", "ops row", "--label", "ops")
	cliMove(t, db, board, k3, "ready")
	cliMove(t, db, board, k3, "blocked", "--note", "needs a human")

	// 4. merge-gate: a held row whose kind-pr artifact's PR is open.
	k4 := cliAdd(t, db, board, "--title", "pr row")
	cliMove(t, db, board, k4, "ready")
	code, out, stderr = run(t, nil, "task", "claim", k4, "--db", db, "--board", board, "--agent", "bob")
	if code != 0 {
		t.Fatalf("task claim: exit %d: %s", code, stderr)
	}
	var claimed struct {
		Task struct {
			Version int `json:"version"`
		} `json:"task"`
	}
	if err := json.Unmarshal(out, &claimed); err != nil {
		t.Fatalf("claim: bad stdout: %v\n%s", err, out)
	}
	code, _, stderr = run(t, nil, "task", "patch", k4, "--db", db, "--board", board,
		"--agent", "bob", "--version", itoa(claimed.Task.Version),
		"--artifacts", `[{"kind":"pr","ref":"42"}]`)
	if code != 0 {
		t.Fatalf("task patch: exit %d: %s", code, stderr)
	}
	code, _, stderr = run(t, nil, "task", "pr", k4, "--db", db, "--board", board,
		"--agent", "bob", "--ref", "42", "--state", "open")
	if code != 0 {
		t.Fatalf("task pr: exit %d: %s", code, stderr)
	}

	// Actor "alice": all four classes hold.
	code, out, stderr = run(t, nil, "attention", "--db", db, "--board", board, "--actor", "alice")
	if code != 0 {
		t.Fatalf("attention: exit %d: %s", code, stderr)
	}
	want := map[string][]string{
		k1: {model.AttentionReviewGate},
		k2: {model.AttentionMention},
		k3: {model.AttentionOpsBlock},
		k4: {model.AttentionMergeGate},
	}
	var page model.Page[model.AttentionEntry]
	if err := json.Unmarshal(out, &page); err != nil {
		t.Fatalf("attention: bad stdout: %v\n%s", err, out)
	}
	if len(page.Items) != len(want) {
		t.Fatalf("want %d entries, got %d: %s", len(want), len(page.Items), out)
	}
	for _, en := range page.Items {
		wantReasons, ok := want[en.Key]
		if !ok {
			t.Fatalf("unexpected entry %q: %s", en.Key, out)
		}
		if len(en.Reasons) != len(wantReasons) {
			t.Fatalf("entry %s: %d reasons, want %d: %s", en.Key, len(en.Reasons), len(wantReasons), out)
		}
		for _, wr := range wantReasons {
			found := false
			for _, r := range en.Reasons {
				if r.Reason == wr {
					found = true
				}
			}
			if !found {
				t.Fatalf("entry %s: reason %q missing: %s", en.Key, wr, out)
			}
		}
	}

	// No actor: only the actor-independent reasons can hold.
	code, out, stderr = run(t, nil, "attention", "--db", db, "--board", board)
	if code != 0 {
		t.Fatalf("attention (no actor): exit %d: %s", code, stderr)
	}
	page = model.Page[model.AttentionEntry]{}
	if err := json.Unmarshal(out, &page); err != nil {
		t.Fatalf("attention: bad stdout: %v\n%s", err, out)
	}
	if len(page.Items) != 2 {
		t.Fatalf("want the 2 actor-independent rows, got %d: %s", len(page.Items), out)
	}
	seen := map[string]bool{}
	for _, en := range page.Items {
		seen[en.Key] = true
	}
	if !seen[k3] || !seen[k4] {
		t.Fatalf("want the ops and pr rows, got: %s", out)
	}
}

// TestAttentionAgentFlag — the identity-flag law: --agent is the
// name on the identity-scoped read verbs; --actor is the deprecated
// alias (one release cycle) — it warns on stderr, produces the same
// window (attention) / deck (summary), and a disagreement refuses.
// (log's --actor is a data filter, not an identity flag — untouched.)
func TestAttentionAgentFlag(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "att.db")
	board := "att"
	code, _, stderr := run(t, nil, "init", "--db", db, "--board", board)
	if code != 0 {
		t.Fatalf("init: exit %d: %s", code, stderr)
	}
	// One mention row so the actor-scoped window is non-empty.
	k := cliAdd(t, db, board, "--title", "mention row")
	cliMove(t, db, board, k, "ready")
	code, _, stderr = run(t, nil, "task", "comment", k, "--db", db, "--board", board,
		"--body", "ping", "--at", "alice")
	if code != 0 {
		t.Fatalf("task comment: exit %d: %s", code, stderr)
	}

	// attention --agent: the name. No warning; the mention row holds.
	code, outAgent, stderr := run(t, nil, "attention", "--db", db, "--board", board, "--agent", "alice")
	if code != 0 {
		t.Fatalf("attention --agent: exit %d: %s", code, stderr)
	}
	if strings.Contains(string(stderr), "deprecated") {
		t.Fatalf("--agent must not warn: %s", stderr)
	}
	var page model.Page[model.AttentionEntry]
	if err := json.Unmarshal(outAgent, &page); err != nil || len(page.Items) != 1 || page.Items[0].Key != k {
		t.Fatalf("attention --agent: want the mention row, got: %s", outAgent)
	}

	// attention --actor: the deprecated alias. Same window, warning
	// on stderr.
	code, outActor, stderr := run(t, nil, "attention", "--db", db, "--board", board, "--actor", "alice")
	if code != 0 {
		t.Fatalf("attention --actor: exit %d: %s", code, stderr)
	}
	if !strings.Contains(string(stderr), "--actor is deprecated") {
		t.Fatalf("the alias must warn on stderr, got: %q", stderr)
	}
	if !bytes.Equal(outAgent, outActor) {
		t.Fatalf("the alias must produce the same window:\n--agent: %s\n--actor: %s", outAgent, outActor)
	}

	// A disagreeing identity refuses (fail-closed, no ambiguity).
	code, _, stderr = run(t, nil, "attention", "--db", db, "--board", board, "--agent", "alice", "--actor", "bob")
	if code == 0 {
		t.Fatal("disagreeing --agent/--actor must be refused")
	}
	if !strings.Contains(string(stderr), "disagree") {
		t.Fatalf("the refusal must name the disagreement: %s", stderr)
	}

	// summary: the same law on the me-section verb.
	code, outAgent, stderr = run(t, nil, "summary", "--db", db, "--board", board, "--agent", "alice")
	if code != 0 {
		t.Fatalf("summary --agent: exit %d: %s", code, stderr)
	}
	if strings.Contains(string(stderr), "deprecated") {
		t.Fatalf("summary --agent must not warn: %s", stderr)
	}
	code, outActor, stderr = run(t, nil, "summary", "--db", db, "--board", board, "--actor", "alice")
	if code != 0 {
		t.Fatalf("summary --actor: exit %d: %s", code, stderr)
	}
	if !strings.Contains(string(stderr), "--actor is deprecated") {
		t.Fatalf("the summary alias must warn on stderr, got: %q", stderr)
	}
	if !bytes.Equal(outAgent, outActor) {
		t.Fatalf("the summary alias must produce the same deck:\n--agent: %s\n--actor: %s", outAgent, outActor)
	}
}
