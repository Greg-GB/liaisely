// SPDX-License-Identifier: AGPL-3.0-only

// integrity_test.go — the LIA-255 CLI pin (the real binary): serve on
// a corrupt DB refuses to start (exit 1) and stderr names the file —
// the exact log line the operator reads. The in-serve refusal
// machinery (both corruption classes) is pinned at the api level
// (internal/api/integrity_test.go).
package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServeCorruptDBRefused(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "corrupt.db")
	if err := os.WriteFile(db, []byte("this is definitely not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := run(t, nil, "serve", "--db", db, "--listen", "127.0.0.1:0", "--token", "t")
	if code != 1 {
		t.Fatalf("serve on a corrupt db: exit %d, want 1\nstderr: %s", code, stderr)
	}
	if !strings.Contains(string(stderr), db) {
		t.Fatalf("the refusal must name the file:\nstderr: %s", stderr)
	}
}
