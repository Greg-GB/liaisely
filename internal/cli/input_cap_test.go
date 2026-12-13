// SPDX-License-Identifier: AGPL-3.0-only

// input_cap_test.go — M13, LIA-318: the 64KB byte cap on the free-text
// mutation inputs, proven on the CLI face: the local-mode refusal is the
// engine's named error verbatim (the bound lives in the engine, so every
// face that drives the same Core agrees on the same error). The real
// binary — the process surface is the contract (the contract_test.go
// precedent).
package cli_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestInputCapCLI(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "board.db")

	// Seed a local board with one task (setup, not the subject).
	code, _, stderr := run(t, nil, "init", "--db", db, "--board", "cap")
	if code != 0 {
		t.Fatalf("init: exit %d: %s", code, stderr)
	}
	code, stdout, stderr := run(t, nil, "task", "add", "--db", db, "--board", "cap", "--title", "cap task")
	if code != 0 {
		t.Fatalf("task add: exit %d: %s", code, stderr)
	}
	var task struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(stdout, &task); err != nil || task.Key == "" {
		t.Fatalf("task add: bad stdout: %v\n%s", err, stdout)
	}

	// Over the cap: the refusal exits non-zero and carries the engine's
	// named error on stderr (the canonical envelope).
	over := strings.Repeat("x", 65537)
	code, _, stderr = run(t, nil, "task", "comment", task.Key, "--body", over, "--db", db, "--board", "cap")
	if code == 0 {
		t.Fatal("over-cap comment body: exit 0, want a refusal")
	}
	if want := "comment body exceeds 65536 bytes"; !strings.Contains(string(stderr), want) {
		t.Fatalf("stderr must carry the named bound %q: %s", want, stderr)
	}

	// At the cap: accepted (no behavior change under the cap).
	at := strings.Repeat("x", 65536)
	code, _, stderr = run(t, nil, "task", "comment", task.Key, "--body", at, "--db", db, "--board", "cap")
	if code != 0 {
		t.Fatalf("cap-sized comment body must be accepted: exit %d: %s", code, stderr)
	}
}
