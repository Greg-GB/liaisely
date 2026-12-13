// SPDX-License-Identifier: AGPL-3.0-only

// why.go — the per-row "why" surface (the review-rules rollout, R1;
// LIA-724, docs/review-rules.md).
//
// `task why <key>` is the human rendering of the decision trace: the
// row's current review decision (who must pass the gate, and why)
// beside the chronological chain that produced it. The default output
// is the human rendering (the point: a person reads why); --json
// carries the raw DecisionTrace (the machine face, the wire shape).
//
// The read is derived (the trace is reconstructable from the durable
// event log — no new state) and anonymous (no thread-read watermark
// stamped, LIA-681: it is a derived view, not the agent's thread
// read).
package cli

import (
	"flag"
	"fmt"
	"os"

	"github.com/Greg-GB/liaisely/internal/model"
)

func (a *App) cmdTaskWhy(args []string) int {
	fs := flag.NewFlagSet("task why", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	jsonOut := fs.Bool("json", false, "the raw DecisionTrace JSON (the wire shape) instead of the human rendering")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 {
		a.failf(model.CodeBadRequest, "task why: <key>")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	tr, err := a.Svc.DecisionTrace(ctx(), key, fs.Arg(0))
	if err != nil {
		return a.fail(err)
	}
	if *jsonOut {
		return a.emit(tr)
	}
	return a.emitWhy(tr)
}

// emitWhy is the human rendering: the decision (or its absence) up
// top, the chain below. The absent-decision line is deliberate — the
// "why no review" answer is a first-class answer, not a gap.
func (a *App) emitWhy(tr *model.DecisionTrace) int {
	w := os.Stdout
	fmt.Fprintf(w, "%s\n", tr.Task)
	if tr.Decision != nil {
		line := "decision: " + tr.Decision.Class
		if tr.Decision.Reviewer != "" {
			line += " (" + tr.Decision.Reviewer + ")"
		}
		line += " — " + tr.Decision.Reason
		if tr.Decision.Rule != "" {
			line += " [rule: " + tr.Decision.Rule + "]"
		}
		line += " (by " + tr.Decision.DecidedBy + ", " + tr.Decision.DecidedAt.Format("2006-01-02T15:04:05Z") + ")"
		fmt.Fprintf(w, "  %s\n", line)
	} else {
		fmt.Fprintln(w, "  decision: none recorded (the pre-routing world: the reviewer field alone decides the gate)")
	}
	if len(tr.Trace) == 0 {
		fmt.Fprintln(w, "  trace: (no decision-relevant events)")
		return 0
	}
	fmt.Fprintln(w, "  trace:")
	for _, s := range tr.Trace {
		fmt.Fprintf(w, "    %s  %s\n", s.At, s.Summary)
	}
	return 0
}
