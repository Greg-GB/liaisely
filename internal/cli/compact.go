// SPDX-License-Identifier: AGPL-3.0-only

// compact.go — the operator verbs for log retention (plan M7 §4.5, D4):
//
//	compact [--board KEY] [--older-than 30d]   archive one pass
//	replay  [--board KEY]                      gapless replay check
//
// Both are LOCAL-MODE ONLY: they operate on the DB file and its archive
// directory, so they run where the DB lives. A remote board compacts via
// its server's --retention job (the same code path); these verbs refuse
// remote mode with an error instead of guessing at a database they cannot
// see.
package cli

import (
	"flag"
	"fmt"
	"strconv"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/retention"
)

// cmdCompact — one archive pass: events older than --older-than on closed
// tasks (end role, no live claim) move to an immutable archive file next
// to the DB; the hot delete runs only after the archive verifies from disk.
func (a *App) cmdCompact(args []string) int {
	fs := flag.NewFlagSet("compact", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key (default: every board)")
	olderThan := fs.String("older-than", "30d", "retention window: 0 (off), a Go duration (24h), Nd (days) or Nw (weeks)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if a.EnvURL != "" {
		a.failf(model.CodeBadRequest, "compact is a local-mode command: run it where the DB lives (a remote board compacts via its server's --retention job)")
		return 1
	}
	ret, err := parseRetention(*olderThan)
	if err != nil {
		a.failf(model.CodeBadRequest, "%v", err)
		return 1
	}
	if err := a.openLocal(*dbPath); err != nil {
		return a.fail(err)
	}
	defer a.local.Close()
	rep, err := retention.Compact(ctx(), a.local, time.Now().UTC(), *board, ret)
	if err != nil {
		return a.fail(err)
	}
	return a.emit(rep)
}

// cmdReplay — the archive-aware gapless check (the M5/M6 "1..N" gate
// across the hot/archive boundary). board scopes the per-board report line
// only; the coverage check is global (seq is a global PK).
func (a *App) cmdReplay(args []string) int {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key for the per-board report line (the gapless check is global)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if a.EnvURL != "" {
		a.failf(model.CodeBadRequest, "replay is a local-mode command: run it where the DB lives")
		return 1
	}
	if err := a.openLocal(*dbPath); err != nil {
		return a.fail(err)
	}
	defer a.local.Close()
	rep, err := retention.Verify(ctx(), a.local, *board)
	if err != nil {
		return a.fail(err)
	}
	return a.emit(rep)
}

// parseRetention parses a retention window: "0" (off), a Go duration
// (24h, 90m), Nd (days) or Nw (weeks). Negative windows are refused.
func parseRetention(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	if d, err := time.ParseDuration(s); err == nil {
		if d < 0 {
			return 0, fmt.Errorf("retention %q: negative windows are refused", s)
		}
		return d, nil
	}
	if n := len(s); n >= 2 && (s[n-1] == 'd' || s[n-1] == 'w') {
		m, err := strconv.Atoi(s[:n-1])
		if err != nil || m < 0 {
			return 0, fmt.Errorf("bad retention %q (want 0, a Go duration, Nd or Nw)", s)
		}
		if s[n-1] == 'd' {
			return time.Duration(m) * 24 * time.Hour, nil
		}
		return time.Duration(m) * 7 * 24 * time.Hour, nil
	}
	return 0, fmt.Errorf("bad retention %q (want 0, a Go duration, Nd or Nw)", s)
}
