// SPDX-License-Identifier: AGPL-3.0-only

// pair_remote_test.go — the `pair` verb's remote surface (M12, LIA-211):
// the pairing block over the wire, and the end-to-end proof the task's
// acceptance asks for — a fresh client (only the pair output's
// credentials, no prior config) pairs, verifies (appears in who), and
// can hit a work route with the minted personal token. Same harness as
// the other remote tests: the same database file served over an
// in-process REST server, driven through the real binary with
// LIAISELY_URL/LIAISELY_TOKEN set (the shared token — the pair
// verb rides the same admin surface as `token add`).
package cli_test

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// TestPairRemote — remote mode: the block's structure (URL, token,
// agent, board, the env line, the verification + law + pointer lines),
// the verification steps working (health without a token; the minted
// token authenticating who/claim), and the re-mint refusal + escape.
func TestPairRemote(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "pair.db")
	runOK(t, nil, nil, "init", "--db", db)

	srv, err := api.New(api.Config{
		Database: db,
		Listen:   "127.0.0.1:0", // served by httptest; never dialed
		Token:    "it-token",
		Version:  "it",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// The operator side: the shared token in LIAISELY_TOKEN (same
	// surface as `token add`).
	sharedEnv := map[string]string{"LIAISELY_URL": ts.URL, "LIAISELY_TOKEN": "it-token"}

	// The pairing: the human block on stdout.
	code, out, errOut := run(t, sharedEnv, "pair", "fresh-agent", "--board", "default")
	if code != 0 {
		t.Fatalf("pair: exit %d, want 0\nstdout: %s\nstderr: %s", code, out, errOut)
	}
	block := string(out)
	for _, want := range []string{
		"Liaisely pairing",
		"agent:      fresh-agent",
		"board:      default",
		"board URL:  " + ts.URL,
		"shown exactly once",
		"LIAISELY_URL=" + ts.URL + "  LIAISELY_TOKEN=lia_",
		"LIAISELY_AGENT=fresh-agent",
		"liaisely health",
		"liaisely who",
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
		if !strings.Contains(block, want) {
			t.Fatalf("block misses %q:\n%s", want, block)
		}
	}

	// Pull the credentials out of the block itself (the fresh client is
	// given ONLY the pair output).
	token := ""
	for _, line := range strings.Split(block, "\n") {
		if i := strings.Index(line, "LIAISELY_TOKEN="); i >= 0 {
			rest := line[i+len("LIAISELY_TOKEN="):]
			if j := strings.IndexAny(rest, " \t"); j >= 0 {
				token = rest[:j]
			} else {
				token = rest
			}
		}
	}
	if !strings.HasPrefix(token, "lia_") {
		t.Fatalf("no personal token in the block's env line:\n%s", block)
	}

	// The fresh client: no prior config — only the block's values.
	freshEnv := map[string]string{
		"LIAISELY_URL":   ts.URL,
		"LIAISELY_TOKEN": token,
		"LIAISELY_AGENT": "fresh-agent",
	}

	// Verification step 1: health, no token (the server is up).
	var h model.Health
	runOK(t, map[string]string{"LIAISELY_URL": ts.URL}, &h, "health")

	// Verification step 2: the minted token authenticates a work route
	// (claim stamps the board touch; nothing ready → task null, exit 0).
	var cr model.ClaimResult
	runOK(t, freshEnv, &cr, "claim")
	if cr.Task != nil {
		t.Fatalf("fresh claim on an empty board: %+v", cr.Task)
	}

	// The agent now appears in the roster (its first board touch made
	// it a member).
	var wp model.WhoPage
	runOK(t, freshEnv, &wp, "who")
	seen := false
	for _, ag := range wp.Items {
		if ag.Name == "fresh-agent" {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("fresh agent missing from who after claim:\n%+v", wp.Items)
	}

	// Re-pair is refused (the store would re-issue silently); the
	// refusal names the escape, and the escape works: revoke, re-pair.
	wantCode(t, sharedEnv, 1, model.CodeBadRequest, "pair", "fresh-agent", "--board", "default")
	runOK(t, sharedEnv, nil, "token", "revoke", "fresh-agent")
	code, out, errOut = run(t, sharedEnv, "pair", "fresh-agent", "--board", "default")
	if code != 0 {
		t.Fatalf("pair after revoke: exit %d\nstdout: %s\nstderr: %s", code, out, errOut)
	}
	if !strings.Contains(string(out), "LIAISELY_TOKEN=lia_") {
		t.Fatalf("re-pair block misses the fresh token:\n%s", out)
	}

	// --json: the same fields as the block, machine-readable.
	var p struct {
		Agent  string `json:"agent"`
		Board  string `json:"board"`
		Mode   string `json:"mode"`
		URL    string `json:"url"`
		Token  string `json:"token"`
		Issued bool   `json:"-"`
	}
	runOK(t, sharedEnv, &p, "pair", "json-agent", "--board", "default", "--json")
	if p.Agent != "json-agent" || p.Board != "default" || p.Mode != "remote" || p.URL != ts.URL {
		t.Fatalf("pair --json: %+v", p)
	}
	if !strings.HasPrefix(p.Token, "lia_") {
		t.Fatalf("pair --json: no token: %+v", p)
	}
}
