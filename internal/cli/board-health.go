// SPDX-License-Identifier: AGPL-3.0-only

// board-health.go — the board health probe verb (LIA-465,
// docs/engine-features.md). Dual-mode like doctor: local (the --db file,
// no server) and remote (LIAISELY_URL over REST). One read with a
// verdict; exit 0 = healthy, 1 = degraded, transport/server errors
// ride the canonical failure (a.fail). `health` (the /healthz liveness
// payload) and `doctor` (the toolset-drift gate) keep their meanings —
// the probe asks a different question (is the SERVER healthy).
package cli

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/Greg-GB/liaisely/internal/model"
)

func (a *App) cmdBoardHealth(args []string) int {
	fs := flag.NewFlagSet("board-health", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key (else $LIAISELY_BOARD, else the sole board)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if err := a.open(*dbPath); err != nil {
		return a.fail(err)
	}
	key := *board
	if key == "" {
		key = os.Getenv("LIAISELY_BOARD")
	}
	if key == "" {
		boards, err := a.Svc.ListBoards(context.Background())
		if err != nil {
			return a.fail(err)
		}
		if len(boards) != 1 {
			a.failf(model.CodeBadRequest, "no board key (--board or $LIAISELY_BOARD): %d boards on this server", len(boards))
			return 1
		}
		key = boards[0].Key
	}
	rep, err := a.Svc.BoardHealth(context.Background(), key)
	if err != nil {
		return a.fail(err)
	}
	fmt.Printf("board %s: %s\n", rep.Board, rep.Verdict)
	for _, chk := range rep.Checks {
		line := fmt.Sprintf("  %-13s %s", chk.Name, chk.Status)
		if chk.Detail != "" {
			line += "  — " + chk.Detail
		}
		fmt.Println(line)
	}
	if rep.Verdict == model.HealthVerdictDegraded {
		return 1
	}
	return 0
}
