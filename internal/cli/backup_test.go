// SPDX-License-Identifier: AGPL-3.0-only

// backup_test.go — the LIA-252 CLI pin, the real binary (the process
// surface is the contract, the contract_test.go precedent): the backup
// verb takes a consistent snapshot of a local DB, refuses an existing
// destination, and refuses remote mode (the owner's route is the remote
// surface). The snapshot restores: the restored DB's export matches the
// source's (exported_at normalized — the two reads are separate
// processes a wall-clock instant apart; the law is about the state, not
// the read's stamp).
package cli_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

func TestBackupCLI(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "board.db")
	to := filepath.Join(tmp, "snap.db")

	// Seed a local board with one task (the real binary, twice).
	code, _, stderr := run(t, nil, "init", "--db", db, "--board", "bkd")
	if code != 0 {
		t.Fatalf("init: exit %d: %s", code, stderr)
	}
	code, _, stderr = run(t, nil, "task", "add", "--db", db, "--board", "bkd", "--title", "bk task")
	if code != 0 {
		t.Fatalf("task add: exit %d: %s", code, stderr)
	}

	// The backup: exit 0, the {file, bytes} machine surface, the file on
	// disk of that size.
	var stdout []byte
	code, stdout, stderr = run(t, nil, "backup", "--db", db, "--to", to)
	if code != 0 {
		t.Fatalf("backup: exit %d: %s", code, stderr)
	}
	var bak struct {
		File  string `json:"file"`
		Bytes int64  `json:"bytes"`
	}
	if err := json.Unmarshal(stdout, &bak); err != nil {
		t.Fatalf("backup: bad JSON: %v\n%s", err, stdout)
	}
	fi, err := os.Stat(to)
	if err != nil {
		t.Fatalf("backup file: %v", err)
	}
	if bak.File != to || bak.Bytes != fi.Size() || bak.Bytes <= 0 {
		t.Fatalf("backup emit = %+v, file %d bytes, want file %s at its real size", bak, fi.Size(), to)
	}

	// Refuse an existing destination (the overwrite footgun): exit 1,
	// the canonical envelope naming it.
	code, _, stderr = run(t, nil, "backup", "--db", db, "--to", to)
	if code == 0 {
		t.Fatalf("second backup over an existing file: exit 0, want a refusal")
	}
	if !strings.Contains(string(stderr), "destination already exists") {
		t.Fatalf("second backup: exit %d, want a refusal naming the existing destination: %s", code, stderr)
	}

	// Refuse remote mode (the init precedent): the verb copies a FILE,
	// and the remote surface is the owner's route.
	code, _, stderr = run(t, map[string]string{"LIAISELY_URL": "http://127.0.0.1:1"},
		"backup", "--db", db, "--to", filepath.Join(tmp, "remote.db"))
	if code == 0 {
		t.Fatalf("remote-mode backup: exit 0, want a refusal")
	}
	if !strings.Contains(string(stderr), "local-mode command") {
		t.Fatalf("remote-mode backup: stderr must name the local-mode law: %s", stderr)
	}

	// Missing --to: a usage error (exit 1, the flag named).
	code, _, stderr = run(t, nil, "backup", "--db", db)
	if code != 1 || !strings.Contains(string(stderr), "--to FILE is required") {
		t.Fatalf("backup without --to: exit code %d: %s", code, stderr)
	}

	// The parity law on the CLI surface: the snapshot restores. The two
	// exports come from separate processes (separate wall-clock
	// instants), so exported_at is normalized before the compare —
	// everything else must match exactly.
	srcOut, err := exportOf(t, db)
	if err != nil {
		t.Fatalf("source export: %v", err)
	}
	snapOut, err := exportOf(t, to)
	if err != nil {
		t.Fatalf("snapshot export: %v", err)
	}
	var src, snap model.Export
	if err := json.Unmarshal(srcOut, &src); err != nil {
		t.Fatalf("source export: %v\n%s", err, srcOut)
	}
	if err := json.Unmarshal(snapOut, &snap); err != nil {
		t.Fatalf("snapshot export: %v\n%s", err, snapOut)
	}
	src.ExportedAt, snap.ExportedAt = time.Time{}, time.Time{}
	srcJSON, err := json.Marshal(src)
	if err != nil {
		t.Fatalf("re-marshal source export: %v", err)
	}
	snapJSON, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("re-marshal snapshot export: %v", err)
	}
	if string(srcJSON) != string(snapJSON) {
		t.Fatalf("snapshot export differs from the source:\nsource:   %s\nsnapshot: %s", srcJSON, snapJSON)
	}
}

// exportOf runs the real binary's export verb on one local DB and
// returns the raw stdout.
func exportOf(t *testing.T, db string) ([]byte, error) {
	t.Helper()
	code, stdout, stderr := run(t, nil, "export", "--db", db)
	if code != 0 {
		return nil, fmt.Errorf("export exit %d: %s", code, stderr)
	}
	return stdout, nil
}
