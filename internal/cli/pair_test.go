// SPDX-License-Identifier: AGPL-3.0-only

// pair_test.go — the `pair` verb's local-mode surface (M12, LIA-211):
// the pairing block is the self-contained onboarding handoff, rendered
// from ONE source (pairOut → pairPrompt), so these tests pin the block's
// structure field by field — every field the task's acceptance names must
// be present, and the local block must carry NO token (local mode:
// filesystem access IS the credential). The remote mode rides the same
// template (pair_remote_test.go pins it over the wire).
package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// TestPairLocalBlock — the local pairing block: identity (agent, board,
// DB path), the flag form of the client config, the verification step,
// the loop and the law, the onboarding pointer — and no token anywhere
// (the local block names the DB path instead).
func TestPairLocalBlock(t *testing.T) {
	v := newVerbApp(t, "default")
	c := v.call(t, "pair", "p1")
	if c.code != 0 {
		t.Fatalf("pair: exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	// Every field the acceptance names — the shared structure the page
	// card and the README example must match (the LIA-52 drift law).
	for _, want := range []string{
		"Liaisely pairing (local board)",
		"agent:    p1",
		"board:    default",
		"local DB: " + v.db,
		"--db " + v.db + " --agent p1",
		"you must appear in the roster",
		"THE LOOP AND THE LAW",
		"claim -> work -> done",
		"REQUIRED",
		"heartbeat",
		"30-minute claim TTL",
		"liaisely wait",
		"never a polling loop",
		"error envelope",
		"docs/quickstart.md",
	} {
		if !strings.Contains(c.stdout, want) {
			t.Fatalf("block misses %q:\n%s", want, c.stdout)
		}
	}
	// The local block carries no token: no URL, no lia_ credential, no
	// LIAISELY_TOKEN line.
	for _, not := range []string{"LIAISELY_TOKEN", "LIAISELY_URL", "lia_"} {
		if strings.Contains(c.stdout, not) {
			t.Fatalf("local block must not carry %q:\n%s", not, c.stdout)
		}
	}
}

// TestPairLocalJSON — the --json variant: the same fields as the block,
// as the struct (for tooling). Local mode: mode local, db set, no token.
func TestPairLocalJSON(t *testing.T) {
	v := newVerbApp(t, "default")
	c := v.call(t, "pair", "p1", "--json")
	if c.code != 0 {
		t.Fatalf("pair --json: exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	var p pairOut
	if err := json.Unmarshal([]byte(c.stdout), &p); err != nil {
		t.Fatalf("pair --json: bad JSON: %v\n%s", err, c.stdout)
	}
	if p.Agent != "p1" || p.Board != "default" || p.Mode != "local" {
		t.Fatalf("pair --json: %+v", p)
	}
	if p.DBPath != v.db {
		t.Fatalf("db %q, want %q (the block must name the path the agent is handed)", p.DBPath, v.db)
	}
	if p.Token != "" || p.URL != "" {
		t.Fatalf("local pair carries no token/url: %+v", p)
	}
}

// tokenCmd calls the token subcommand in-process. The `token` verb sits
// in Main's top-level switch (not dispatch()), so verbApp.call can't
// reach it — the direct call is the in-package shape for it.
func (v *verbApp) tokenCmd(t *testing.T, args ...string) captured {
	t.Helper()
	full := append(append([]string{}, args...), "--db", v.db)
	return runCaptured(t, func() int { return v.a.cmdToken(full) })
}

// TestPairRefusesReMint — pair over an existing token is refused (the
// store would re-issue silently and invalidate the running credential).
// Local mode mints no token of its own (the block carries the DB path
// instead), so the guard is pinned around a `token add` mint: refusal
// (naming the escape), then the escape itself (revoke, then pair).
func TestPairRefusesReMint(t *testing.T) {
	v := newVerbApp(t, "default")
	if c := v.tokenCmd(t, "add", "p1"); c.code != 0 {
		t.Fatalf("token add: exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	c := v.call(t, "pair", "p1")
	if c.code != 1 {
		t.Fatalf("re-mint: exit %d, want 1\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	if !strings.Contains(c.stderr, "BAD_REQUEST") || !strings.Contains(c.stderr, "revoke") {
		t.Fatalf("refusal must name the escape:\n%s", c.stderr)
	}
	// The escape: revoke, then pair prints the block again (no token
	// row left to refuse over).
	if c := v.tokenCmd(t, "revoke", "p1"); c.code != 0 {
		t.Fatalf("token revoke: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if c := v.call(t, "pair", "p1"); c.code != 0 {
		t.Fatalf("pair after revoke: exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
}

// TestPairHelpRunsNothing — `pair --help` is a lookup: exit 0, usage on
// stderr, empty stdout, and NO token minted for an agent named "--help".
func TestPairHelpRunsNothing(t *testing.T) {
	v := newVerbApp(t, "default")
	c := v.call(t, "pair", "--help")
	if c.code != 0 {
		t.Fatalf("pair --help: exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	if c.stdout != "" {
		t.Fatalf("pair --help: stdout must be empty, got %s", c.stdout)
	}
	if !strings.Contains(c.stderr, "Usage of pair") {
		t.Fatalf("pair --help: stderr must carry the usage: %s", c.stderr)
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	c = v.tokenCmd(t, "list")
	if c.code != 0 {
		t.Fatalf("token list: exit %d\nstderr: %s", c.code, c.stderr)
	}
	if err := json.Unmarshal([]byte(c.stdout), &list); err != nil {
		t.Fatalf("token list: bad JSON: %v\n%s", err, c.stdout)
	}
	for _, it := range list.Items {
		if it["agent"] == "--help" {
			t.Fatalf("a token was minted for the --help agent: %+v", it)
		}
	}
}

// TestPairUsage — no agent name: BAD_REQUEST with the usage line (the
// envelope decodes to the canonical message; the JSON escapes the
// angle brackets, so the check is on the decoded field, not the bytes).
func TestPairUsage(t *testing.T) {
	v := newVerbApp(t, "default")
	c := v.call(t, "pair")
	if c.code != 1 {
		t.Fatalf("pair: exit %d, want 1\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	var env model.ErrorEnvelope
	if err := json.Unmarshal([]byte(strings.TrimSpace(c.stderr)), &env); err != nil {
		t.Fatalf("stderr is not the canonical envelope: %v\n%s", err, c.stderr)
	}
	if env.Error.Code != model.CodeBadRequest {
		t.Fatalf("code %q, want BAD_REQUEST\n%s", env.Error.Code, c.stderr)
	}
	if env.Error.Message != "usage: pair <agent>" {
		t.Fatalf("message %q\n%s", env.Error.Message, c.stderr)
	}
}
