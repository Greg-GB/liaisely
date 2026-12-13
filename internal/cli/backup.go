// SPDX-License-Identifier: AGPL-3.0-only

// backup.go — the consistent online backup verb (LIA-252).
//
// Local-mode only (the `init` precedent): the verb copies a DB FILE, and
// the remote surface for the same act is the owner-gated
// GET /api/v1/backup route (internal/api/backup.go) — the operator
// curls it with the shared token, the agent's work routes never touch
// it. A live local DB is fine: VACUUM INTO takes a consistent snapshot
// while writers proceed (the parity law is pinned in
// internal/store/backup_test.go).
package cli

import (
	"flag"
	"os"
	"path/filepath"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// cmdBackup takes one consistent snapshot of a local DB:
//
//	liaisely backup --db PATH --to FILE
//
// --to is required and must not exist: a backup silently overwriting a
// previous one is a footgun (store.Backup refuses too — the verb says
// so first, in the canonical envelope). The emit is the machine surface:
// the file and its size.
func (a *App) cmdBackup(args []string) int {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	to := fs.String("to", "", "destination file (required; must not exist)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("backup: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if a.EnvURL != "" {
		return a.fail(model.New(model.CodeBadRequest, "backup is a local-mode command; clear LIAISELY_URL (the remote surface is GET /api/v1/backup, the owner's route)"))
	}
	if *to == "" {
		return a.usageFail("backup: --to FILE is required")
	}
	if _, err := os.Stat(*to); err == nil {
		return a.fail(model.New(model.CodeBadRequest, "backup: destination already exists: "+*to+" (a backup never overwrites a previous snapshot)"))
	}
	if err := a.openLocal(*db); err != nil {
		return a.fail(err)
	}
	dst := filepath.Clean(*to)
	if err := store.Backup(ctx(), a.local, dst); err != nil {
		return a.fail(model.Internalf("%v", err))
	}
	fi, err := os.Stat(dst)
	if err != nil {
		return a.fail(model.Internalf("backup: %v", err))
	}
	return a.emit(map[string]any{"file": dst, "bytes": fi.Size()})
}
