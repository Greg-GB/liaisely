// SPDX-License-Identifier: AGPL-3.0-only

// backup.go — the consistent online backup (LIA-252): a snapshot of the
// whole database without stopping the server.
//
// VACUUM INTO is the mechanism: one statement that writes a fully
// consistent copy of the database as of one instant. It needs no lock
// upgrade (the writer's state is read under the WAL's normal shared
// access), so it runs against a live server with concurrent writes —
// the stop-copy path stays only the documented fallback
// (docs/operations.md). The output passes the I5 parity law: restore
// the file, the board serves the same state.
package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Backup writes a consistent snapshot of the database db to dst
// (VACUUM INTO). dst must not exist: VACUUM INTO creates the file, and a
// backup silently overwriting a previous one is a footgun — the caller
// picks the destination (the CLI refuses an existing --to, the serve
// job's names are per-second). The snapshot is a standalone database:
// open it with Open and it serves the state the backup captured.
func Backup(ctx context.Context, db *DB, dst string) error {
	// Single-quote the path the way SQLite wants: the statement is
	// VACUUM INTO 'path', with embedded quotes doubled.
	quoted := "'" + strings.ReplaceAll(dst, "'", "''") + "'"
	if _, err := db.ExecContext(ctx, "VACUUM INTO "+quoted); err != nil {
		return fmt.Errorf("backup to %s: %w", dst, err)
	}
	return nil
}

// SnapshotName is the serve job's snapshot file name for an instant:
// lexicographic order of the names is chronological order (the UTC
// stamp is sortable), which is what the retention prune sorts on.
func SnapshotName(stamp string) string {
	return "liaisely-" + stamp + ".db"
}

// PruneSnapshots keeps the newest keep files named like SnapshotName in
// dir and removes the older ones (the serve job's retention step,
// LIA-252). It returns the removed file names, oldest first. Files that
// do not match the snapshot pattern (anything an operator put there)
// are never touched. keep <= 0 prunes nothing.
func PruneSnapshots(dir string, keep int) ([]string, error) {
	if keep <= 0 {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("list snapshots in %s: %w", dir, err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if strings.HasPrefix(n, "liaisely-") && strings.HasSuffix(n, ".db") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	if len(names) <= keep {
		return nil, nil
	}
	var removed []string
	for _, n := range names[:len(names)-keep] {
		p := filepath.Join(dir, n)
		if err := os.Remove(p); err != nil {
			return removed, fmt.Errorf("prune %s: %w", p, err)
		}
		removed = append(removed, n)
	}
	return removed, nil
}
