// SPDX-License-Identifier: AGPL-3.0-only

// prune.go — the archive-prune verb (plan M8 D4):
//
//	prune [--board KEY] [--window 30d] [--dry-run]
//
// Deletes the payloads of archives older than the window. Deletion is
// manifest-gated, the mirror image of compact's verify-before-delete:
// the stored bytes are verified against the manifest (sha256 + row count)
// before anything is removed; on any mismatch the file is kept and the
// mismatch reported. The manifest survives, marked pruned_at — it is the
// record that justifies the missing payload to `replay`, which is
// prune-aware (a marked-pruned range is a policy hole, never a gap).
//
// LOCAL-MODE ONLY, like compact/replay: it operates on the archive
// directory next to the DB, so it runs where the DB lives. A remote board
// is pruned by its operator, on the host. --window 0 (the default) is a
// zero-behaviour no-op: pruning is explicitly opt-in.
package cli

import (
	"flag"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/retention"
)

// cmdPrune — one prune pass: the payloads of archives strictly older than
// --window are verified against their manifests and deleted; each manifest
// is marked pruned_at (retained as the record that justifies the hole to
// `replay`). --dry-run verifies and reports what would be pruned, changing
// nothing.
func (a *App) cmdPrune(args []string) int {
	fs := flag.NewFlagSet("prune", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key (default: every board; --board prunes only that board's single-board archives)")
	window := fs.String("window", "0", "prune window: 0 (off — nothing is deleted), a Go duration (24h), Nd (days) or Nw (weeks)")
	dryRun := fs.Bool("dry-run", false, "verify and report what would be pruned; change nothing")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if a.EnvURL != "" {
		a.failf(model.CodeBadRequest, "prune is a local-mode command: run it where the DB lives")
		return 1
	}
	w, err := parseRetention(*window)
	if err != nil {
		a.failf(model.CodeBadRequest, "bad prune window %q (want 0, a Go duration, Nd or Nw)", *window)
		return 1
	}
	if err := a.openLocal(*dbPath); err != nil {
		return a.fail(err)
	}
	defer a.local.Close()
	rep, err := retention.Prune(a.local, time.Now().UTC(), *board, w, *dryRun)
	if err != nil {
		return a.fail(err)
	}
	return a.emit(rep)
}
