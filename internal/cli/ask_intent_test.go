// SPDX-License-Identifier: AGPL-3.0-only

// ask_intent_test.go — M13, LIA-314: the ask verb's deterministic
// intent layer on the CLI face. The real binary on a local DB (the
// process surface is the contract, the contract_test.go precedent).
// Seeds one row per class through the CLI verbs, then asks each v1
// intent and checks the plain-text rule answer (no LLM — env() strips
// LLM_* so the E5 surface is absent); pins the fail-closed side:
// a no-match question gets the verb list (exit 0, never a guess), a
// nonexistent key gets the underlying call's named error (exit 1),
// and the E5 pin question ("ready tasks") keeps falling through.
package cli_test

import (
	"path/filepath"
	"strings"
	"testing"
)

// seedAskBoard builds one board with one row per class the intents
// need: blocked, ready, a review row (reviewer alice, held by bob),
// and a second row bob holds (the myqueue/attention actor).
func seedAskBoard(t *testing.T, db, board string) (ready, blocked, review, held string) {
	t.Helper()
	code, _, stderr := run(t, nil, "init", "--db", db, "--board", board)
	if code != 0 {
		t.Fatalf("init: exit %d: %s", code, stderr)
	}

	// The blocked row (a blocked move needs a note).
	blocked = cliAdd(t, db, board, "--title", "blocked row")
	cliMove(t, db, board, blocked, "ready")
	cliMove(t, db, board, blocked, "blocked", "--note", "needs a human")

	// The ready row.
	ready = cliAdd(t, db, board, "--title", "ready row")
	cliMove(t, db, board, ready, "ready")

	// The review row (claim, then the holder moves it to review).
	review = cliAdd(t, db, board, "--title", "review row", "--reviewer", "alice")
	cliMove(t, db, board, review, "ready")
	code, _, stderr = run(t, nil, "task", "claim", review, "--db", db, "--board", board, "--agent", "bob")
	if code != 0 {
		t.Fatalf("task claim %s: exit %d: %s", review, code, stderr)
	}
	cliMove(t, db, board, review, "review", "--agent", "bob")

	// Bob's held row (the myqueue actor's queue).
	held = cliAdd(t, db, board, "--title", "held row")
	cliMove(t, db, board, held, "ready")
	code, _, stderr = run(t, nil, "task", "claim", held, "--db", db, "--board", board, "--agent", "bob")
	if code != 0 {
		t.Fatalf("task claim %s: exit %d: %s", held, code, stderr)
	}
	return ready, blocked, review, held
}

// ask runs the ask verb and returns (exit code, stdout, stderr).
func ask(t *testing.T, db, board, agent, q string) (int, string, string) {
	t.Helper()
	over := map[string]string{}
	if agent != "" {
		over["LIAISELY_AGENT"] = agent
	}
	code, out, errOut := run(t, over, "ask", q, "--db", db, "--board", board)
	return code, string(out), string(errOut)
}

func TestAskIntent_RulePath(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "ask.db")
	board := "askb"
	ready, blocked, review, held := seedAskBoard(t, db, board)

	// blocked — plain text, not a JSON envelope.
	code, out, errOut := ask(t, db, board, "", `what's blocked`)
	if code != 0 {
		t.Fatalf("ask blocked: exit %d: %s", code, errOut)
	}
	if strings.HasPrefix(strings.TrimSpace(out), "{") {
		t.Fatalf("rule answers are plain text, not JSON:\n%s", out)
	}
	if !strings.Contains(out, blocked) || !strings.Contains(out, "blocked") {
		t.Errorf("blocked answer = %q, want the row %s in status blocked", out, blocked)
	}
	if strings.Contains(out, ready) || strings.Contains(out, review) {
		t.Errorf("blocked answer leaks other rows:\n%s", out)
	}

	// ready.
	code, out, errOut = ask(t, db, board, "", `what's ready`)
	if code != 0 {
		t.Fatalf("ask ready: exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, ready) || !strings.Contains(out, "ready") {
		t.Errorf("ready answer = %q, want the row %s", out, ready)
	}

	// status of <key> — the get read: key line plus the reviewer.
	code, out, errOut = ask(t, db, board, "", "status of "+review)
	if code != 0 {
		t.Fatalf("ask status: exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, review) || !strings.Contains(out, "review") {
		t.Errorf("status answer = %q, want the row %s in review", out, review)
	}
	if !strings.Contains(out, "reviewer: alice") {
		t.Errorf("status answer missing the reviewer:\n%s", out)
	}

	// in review.
	code, out, errOut = ask(t, db, board, "", `what's in review`)
	if code != 0 {
		t.Fatalf("ask review: exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, review) {
		t.Errorf("review answer = %q, want the row %s", out, review)
	}

	// myqueue — the actor is the acting identity (env LIAISELY_AGENT).
	code, out, errOut = ask(t, db, board, "bob", `what's in my queue`)
	if code != 0 {
		t.Fatalf("ask myqueue: exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, held) {
		t.Errorf("myqueue answer = %q, want bob's held row %s", out, held)
	}
	if strings.Contains(out, blocked) || strings.Contains(out, ready) {
		t.Errorf("myqueue answer leaks other rows:\n%s", out)
	}

	// attention — the review-gate class for the reviewer.
	code, out, errOut = ask(t, db, board, "alice", `what needs my attention`)
	if code != 0 {
		t.Fatalf("ask attention: exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, review) || !strings.Contains(out, "review-gate") {
		t.Errorf("attention answer = %q, want the review row %s (review-gate)", out, review)
	}

	// who — the board roster (bob touched it in local mode).
	code, out, errOut = ask(t, db, board, "", `who's alive`)
	if code != 0 {
		t.Fatalf("ask who: exit %d: %s", code, errOut)
	}
	if strings.HasPrefix(strings.TrimSpace(out), "{") {
		t.Fatalf("rule answers are plain text, not JSON:\n%s", out)
	}
	if !strings.Contains(out, "bob") {
		t.Errorf("who answer = %q, want bob in the roster", out)
	}
}

func TestAskIntent_NoMatchVerbList(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "ask.db")
	board := "askb"
	seedAskBoard(t, db, board)

	// The E5 pin question: it matches NO rule and the LLM surface is
	// absent (env() strips LLM_*) → the verb list, exit 0.
	code, out, errOut := ask(t, db, board, "", "ready tasks")
	if code != 0 {
		t.Fatalf("ask no-match: exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "no intent matched") {
		t.Fatalf("no-match must print the verb list:\n%s", out)
	}
	for _, frag := range []string{`what's blocked`, "who's alive", "status of <KEY>"} {
		if !strings.Contains(out, frag) {
			t.Errorf("verb list missing %q:\n%s", frag, out)
		}
	}

	// A malformed key matches no rule: same fail-closed answer.
	code, out, errOut = ask(t, db, board, "", "status of nope")
	if code != 0 {
		t.Fatalf("ask bad key: exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "no intent matched") {
		t.Fatalf("bad-key no-match must print the verb list:\n%s", out)
	}
}

func TestAskIntent_NamedError(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "ask.db")
	board := "askb"
	seedAskBoard(t, db, board)

	// A well-formed key that does not exist matches the rule; the
	// underlying call's named error passes through (exit 2, NOT_FOUND
	// class — the house mapping).
	code, out, errOut := ask(t, db, board, "", "status of LIA-999")
	if code != 2 {
		t.Fatalf("ask absent key: exit %d (want 2): %s", code, errOut)
	}
	if !strings.Contains(errOut, "LIA-999") {
		t.Errorf("named error must name the key:\nstderr: %s\nstdout: %s", errOut, out)
	}
	if !strings.Contains(errOut, "NOT_FOUND") {
		t.Errorf("named error must carry the NOT_FOUND code:\n%s", errOut)
	}
}

func TestAskIntent_UnknownBoard(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "ask.db")
	board := "askb"
	seedAskBoard(t, db, board)

	// The board resolves before the match: an unknown board is a named
	// 404 (exit 2, NOT_FOUND class) even for a matching question.
	code, _, errOut := run(t, nil, "ask", `what's blocked`, "--db", db, "--board", "nope")
	if code != 2 {
		t.Fatalf("ask unknown board: exit %d (want 2)", code)
	}
	if !strings.Contains(string(errOut), "NOT_FOUND") {
		t.Errorf("unknown board must be a named 404:\n%s", errOut)
	}
}
