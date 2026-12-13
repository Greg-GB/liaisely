// SPDX-License-Identifier: AGPL-3.0-only

// account_local_test.go — the mode B floor tests (M12 #3, LIA-153):
// the in-process (white box) coverage of the surfaces the black-box
// binary tests cannot instrument — the token verbs' local paths with the
// new --board flag, and Main's top-level `account` routing (the CLI's
// process surface is exercised end-to-end by the cli_test package; the
// coverage floor needs the in-process lines).
package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// TestTokenVerbLocalBoardFlag — the token verbs' local paths honour the
// mode B --board flag (they parse it; local mode ignores it — the ACL is
// a wire law, and local mode has no shared token to enforce it with).
func TestTokenVerbLocalBoardFlag(t *testing.T) {
	v := newVerbApp(t, "default")

	// add: the --board flag is parsed and ignored locally.
	c := v.tokenCmd(t, "add", "w1", "--board", "mb")
	if c.code != 0 {
		t.Fatalf("token add (local, --board): exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	var tr model.TokenResult
	if err := json.Unmarshal([]byte(c.stdout), &tr); err != nil {
		t.Fatalf("token add: bad JSON: %v\n%s", err, c.stdout)
	}
	if tr.Agent != "w1" || tr.Token == "" {
		t.Fatalf("token add result = %+v", tr)
	}

	// list: the local path reads the DB (one row now), --board parsed.
	c = v.tokenCmd(t, "list", "--board", "mb")
	if c.code != 0 {
		t.Fatalf("token list (local, --board): exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	var list tokenListOut
	if err := json.Unmarshal([]byte(c.stdout), &list); err != nil {
		t.Fatalf("token list: bad JSON: %v\n%s", err, c.stdout)
	}
	// The init actor (resolveAgent("") -> "cli" when LIAISELY_AGENT is
	// unset) carries its own tokenless row: filter, don't count.
	var w1 *model.TokenInfo
	for i := range list.Items {
		if list.Items[i].Agent == "w1" {
			w1 = &list.Items[i]
		}
	}
	if w1 == nil || !w1.HasToken {
		t.Fatalf("token list = %+v (want w1 with token)", list.Items)
	}

	// revoke: the --board flag is parsed and ignored locally.
	c = v.tokenCmd(t, "revoke", "w1", "--board", "mb")
	if c.code != 0 {
		t.Fatalf("token revoke (local, --board): exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	var out struct {
		Agent   string `json:"agent"`
		Revoked bool   `json:"revoked"`
	}
	if err := json.Unmarshal([]byte(c.stdout), &out); err != nil {
		t.Fatalf("token revoke: bad JSON: %v\n%s", err, c.stdout)
	}
	if out.Agent != "w1" || !out.Revoked {
		t.Fatalf("token revoke result = %+v", out)
	}
}

// TestMainAccountRouting — Main's top-level switch routes `account` to
// cmdAccount (the new case; the black-box suite covers the process
// surface, the floor needs the in-process line).
func TestMainAccountRouting(t *testing.T) {
	v := newVerbApp(t, "default")

	// A deterministic config file: loadConfigFile (inside Main) backfills
	// empty LIAISELY_* env from it, so point it at an empty object.
	cfg := filepath.Join(t.TempDir(), "cfg.json")
	if err := os.WriteFile(cfg, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("LIAISELY_CONFIG", cfg)
	t.Setenv("LIAISELY_URL", "") // local mode

	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"liaisely", "account", "list", "--db", v.db}

	c := runCaptured(t, func() int { return Main("t") })
	if c.code != 0 {
		t.Fatalf("Main(account list): exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	if !strings.Contains(c.stdout, `"items"`) {
		t.Fatalf("Main(account list) stdout = %s, want the account page", c.stdout)
	}
}
