// SPDX-License-Identifier: AGPL-3.0-only

// pairing_test.go — the pairing block's renderer (M13, LIA-212): Prompt
// is the ONE source every surface renders from (the `liaisely pair`
// verb, the board page's card, the README example), so the block's
// structure is pinned here per mode. The surfaces pin the rendered text
// against this source (the cli pair tests over the wire, the board page
// test byte-for-byte); this file pins the source itself.
package pairing

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestPromptRemote — the remote block: identity with the three client
// values (URL, the one-time token, the agent name), the token-shown-once
// warning, both client forms (env, config) carrying the SAME values, the
// verification step, and the law tail.
func TestPromptRemote(t *testing.T) {
	got := Prompt(Out{
		Mode:  "remote",
		Agent: "agent-a",
		Board: "board-b",
		URL:   "http://board.example:8790",
		Token: "tok_1",
	})
	for _, want := range []string{
		"Liaisely pairing — hand this block to the agent verbatim.",
		"IDENTITY",
		"agent:      agent-a",
		"board:      board-b",
		"board URL:  http://board.example:8790",
		"token:      tok_1",
		"The token is shown exactly once — store it now. Only its hash",
		"SET UP THE CLIENT (either form — same three values)",
		"env:     LIAISELY_URL=http://board.example:8790  LIAISELY_TOKEN=tok_1  LIAISELY_AGENT=agent-a",
		"config:  your client's board-server entry in its MCP/config file —",
		"VERIFY (before any work)",
		"liaisely health      # no token — the server is up and answers",
		"liaisely who         # with the env set: you must appear in the roster",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("remote block missing %q:\n%s", want, got)
		}
	}
	// The remote block carries no local-mode line.
	if strings.Contains(got, "local DB") {
		t.Fatalf("remote block carries a local line:\n%s", got)
	}
}

// TestPromptLocal — the local block: identity names the DB path instead
// of the URL, there is NO token (filesystem access is the credential),
// and the client form is the --db/--agent flags on every verb.
func TestPromptLocal(t *testing.T) {
	got := Prompt(Out{
		Mode:   "local",
		Agent:  "agent-a",
		Board:  "board-b",
		DBPath: "data/board.db",
	})
	for _, want := range []string{
		"Liaisely pairing (local board) — hand this block to the agent verbatim.",
		"IDENTITY",
		"agent:    agent-a",
		"board:    board-b",
		"local DB: data/board.db",
		"(no token: local mode talks to the DB file directly —",
		"SET UP THE CLIENT",
		"every verb takes:  --db data/board.db --agent agent-a",
		"liaisely who --db data/board.db --agent agent-a   # you must appear in the roster",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("local block missing %q:\n%s", want, got)
		}
	}
	// The local block carries no IDENTITY token line: the identity line
	// starts with two spaces then "token:"; the "(no token: …)" warning
	// line starts with "(no" after the indent.
	if strings.Contains(got, "\n  token:") {
		t.Fatalf("local block carries an identity token line:\n%s", got)
	}
}

// TestPromptTailIsTheLaw — the mode-independent tail: both blocks end
// with the same law-and-onboarding lines (the law is one law, on every
// face), from "THE LOOP AND THE LAW" to the end.
func TestPromptTailIsTheLaw(t *testing.T) {
	remote := Prompt(Out{Mode: "remote", Agent: "a", Board: "b", URL: "u", Token: "t"})
	local := Prompt(Out{Mode: "local", Agent: "a", Board: "b", DBPath: "d"})

	i := strings.Index(remote, "THE LOOP AND THE LAW")
	j := strings.Index(local, "THE LOOP AND THE LAW")
	if i < 0 || j < 0 {
		t.Fatalf("law tail missing: remote=%d local=%d", i, j)
	}
	if remote[i:] != local[j:] {
		t.Fatalf("the law tail drifted between modes:\n--- remote ---\n%s\n--- local ---\n%s", remote[i:], local[j:])
	}
	for _, want := range []string{
		"claim -> work -> done — the done note is REQUIRED (what proves it)",
		"claim doubles as your heartbeat",
		"one bounded long-poll (liaisely wait) — never a polling loop",
		"a refusal is the canonical error envelope",
		"FULL ONBOARDING",
		"docs/quickstart.md",
	} {
		if !strings.Contains(remote[i:], want) {
			t.Fatalf("law tail missing %q", want)
		}
	}
}

// TestOutJSON — the --json variant: local mode omits the token/url,
// remote omits the db path (omitempty on the wire contract).
func TestOutJSON(t *testing.T) {
	var local Out
	if err := json.Unmarshal([]byte(`{"agent":"a","board":"b","mode":"local","db":"d"}`), &local); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if local.Token != "" || local.URL != "" {
		t.Fatalf("local Out carries remote fields: %+v", local)
	}
	localOut, err := json.Marshal(local)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(localOut), `"token"`) || strings.Contains(string(localOut), `"url"`) {
		t.Fatalf("local JSON carries token/url keys: %s", localOut)
	}
	if !strings.Contains(string(localOut), `"db":"d"`) {
		t.Fatalf("local JSON lost the db path: %s", localOut)
	}

	var remote Out
	if err := json.Unmarshal([]byte(`{"agent":"a","board":"b","mode":"remote","url":"u","token":"t"}`), &remote); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	remoteOut, err := json.Marshal(remote)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(remoteOut), `"db"`) {
		t.Fatalf("remote JSON carries a db path: %s", remoteOut)
	}
	if !strings.Contains(string(remoteOut), `"token":"t"`) {
		t.Fatalf("remote JSON lost the token: %s", remoteOut)
	}
}
