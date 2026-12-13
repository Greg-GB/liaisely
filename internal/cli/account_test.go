// SPDX-License-Identifier: AGPL-3.0-only

// account_test.go — the `account` verb's local-mode surface (M12 #3,
// LIA-153, mode B), over the real binary like the token tests: add (the
// token is printed exactly once), list (token state + owned boards),
// revoke (the row survives), delete (refused while it owns boards —
// ownership is security state). Remote mode rides the admin surface
// (the server enforces the shared token); local mode talks to the DB
// file directly — filesystem access IS admin there, so no credential is
// involved.
package cli_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

func TestAccountLocalLifecycle(t *testing.T) {
	db := filepath.Join(t.TempDir(), "acc.db")
	runOK(t, nil, nil, "init", "--db", db, "--board", "default")

	// add: the token is printed once.
	var add struct {
		model.AccountResult
	}
	runOK(t, nil, &add, "account", "add", "alice", "--db", db)
	if add.Name != "alice" || !strings.HasPrefix(add.Token, "lia_") {
		t.Fatalf("account add result = %+v", add)
	}

	// list: the token state, no owned boards (the init board was
	// created by the CLI identity, not an account).
	var list struct {
		Items []model.Account `json:"items"`
	}
	runOK(t, nil, &list, "account", "list", "--db", db)
	if len(list.Items) != 1 || list.Items[0].Name != "alice" || !list.Items[0].HasToken || len(list.Items[0].Boards) != 0 {
		t.Fatalf("account list = %+v", list.Items)
	}

	// revoke: the token slot clears, the row survives.
	runOK(t, nil, nil, "account", "revoke", "alice", "--db", db)
	var list2 struct {
		Items []model.Account `json:"items"`
	}
	runOK(t, nil, &list2, "account", "list", "--db", db)
	if len(list2.Items) != 1 || list2.Items[0].HasToken {
		t.Fatalf("after revoke the row survives with no token: %+v", list2.Items)
	}
	// Revoking an unknown account: the NOT_FOUND class (exit 2).
	if code, _, _ := run(t, nil, "account", "revoke", "nobody", "--db", db); code != 2 {
		t.Fatalf("revoke unknown: exit %d, want 2", code)
	}

	// delete: the boardless account is removed; again: not found.
	runOK(t, nil, nil, "account", "delete", "alice", "--db", db)
	if code, _, _ := run(t, nil, "account", "delete", "alice", "--db", db); code != 2 {
		t.Fatalf("delete unknown: exit %d, want 2", code)
	}
}

func TestAccountLocalDeleteRefusedWhileOwned(t *testing.T) {
	db := filepath.Join(t.TempDir(), "acc.db")
	runOK(t, nil, nil, "init", "--db", db, "--board", "default")
	runOK(t, nil, nil, "account", "add", "alice", "--db", db)

	// The account creates a board under its own identity: the
	// ownership law records it (the engine, not the caller, decides).
	runOK(t, nil, nil, "board", "create", "--name", "owned", "--key", "owned",
		"--agent", "alice", "--db", db)
	var list struct {
		Items []model.Account `json:"items"`
	}
	runOK(t, nil, &list, "account", "list", "--db", db)
	if len(list.Items) != 1 || len(list.Items[0].Boards) != 1 || list.Items[0].Boards[0] != "owned" {
		t.Fatalf("the account owns its board: %+v", list.Items)
	}

	// Deleting while it owns boards is refused (the CONFLICT class,
	// exit 4), and the refusal names the board.
	code, _, stderr := run(t, nil, "account", "delete", "alice", "--db", db)
	if code != 4 {
		t.Fatalf("delete while owned: exit %d, want 4\nstderr: %s", code, stderr)
	}
	if !strings.Contains(string(stderr), "owned") {
		t.Fatalf("the refusal must name the board: %s", stderr)
	}
	// The envelope is canonical (the CLI face owns no shape of its own).
	env, ok := stderrEnvelope(stderr)
	if !ok || env.Error.Code != model.CodeConflict {
		t.Fatalf("delete refusal envelope = %+v (ok=%v), want CONFLICT", env, ok)
	}
}
