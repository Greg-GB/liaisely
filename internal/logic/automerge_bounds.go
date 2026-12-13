// SPDX-License-Identifier: AGPL-3.0-only

package logic

import (
	"context"
	"database/sql"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// FileDelta is one file's share of a PR's diff: its path plus the
// per-file additions and deletions the line-bound count sums. It is the
// files endpoint's per-file shape in its minimal form — one read serves
// both the bound's count and the sensitive-paths list (the poller's
// one paid read per sweep).
type FileDelta struct {
	Path      string
	Additions int
	Deletions int
}

// NonTestLineCount is the auto-merge line bound's count law (the
// owner's decision (a) on the line bound): the bound measures the
// volume of SHIPPED code — the cumulative additions+deletions over the
// files that are not Go test files (*_test.go). The file bound is
// unchanged (it counts files, not lines).
//
// The fallback is what the caller counts when the per-file list is
// unavailable (a failed read, a page-truncated read): the PR's
// cumulative total — the pre-decision behavior. The fallback direction
// is fail-closed: a degraded read can only over-count (refuse), never
// under-count (merge). An empty list is the unavailable shape: the
// fallback stands.
func NonTestLineCount(files []FileDelta, fallback int) int {
	if len(files) == 0 {
		return fallback
	}
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f.Path, "_test.go") {
			continue
		}
		n += f.Additions + f.Deletions
	}
	return n
}

// SetAutoMergeBounds replaces the board-level override of the
// diff-bound gate's bounds (M13, LIA-577): the live bound the auto-
// merge gate uses for this board, read per gate evaluation with the
// precedence board > startup env > documented constant.
//
// Operator-class only (the same class law as the workflow's gate
// field, docs/engine-law.md §4): the bounds are a gate
// decision — the agent class is refused with FORBIDDEN before any
// write, and no event is written; the refusal leaves no trace but
// itself. An operator-class write is live: the next gate evaluation
// reads the new bound, no restart.
//
// 0 for a bound clears it back to the startup env resolution; a
// negative value is a client error (the engine never stores a value
// the gate cannot use).
func (c *Core) SetAutoMergeBounds(ctx context.Context, board string, maxFiles, maxLines int, actor string, caller model.CallerClass) (*model.Board, error) {
	if maxFiles < 0 || maxLines < 0 {
		return nil, model.BadRequest("automerge bounds must be 0 (inherit) or a positive count")
	}
	if caller == model.CallerAgent {
		return nil, model.New(model.CodeForbidden, "the board's auto-merge bounds are operator-only (they are a gate decision — set them from the operator surface, e.g. the local CLI)")
	}
	now := c.clock.Now()
	var seqs []int64
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		if _, _, err := c.boardAndWorkflow(ctx, tx, board); err != nil {
			return err
		}
		if err := c.touchAgentTx(ctx, tx, board, actor, now); err != nil {
			return err
		}
		if err := store.SetBoardAutoMergeBounds(ctx, tx, board, int64(maxFiles), int64(maxLines)); err != nil {
			return model.Internalf("set board auto-merge bounds: %v", err)
		}
		s, err := store.AppendEvent(ctx, tx, board, nil, string(model.EventAutoMergeBoundsSet), actor,
			dataJSON(map[string]any{"field": "automerge_bounds", "max_files": maxFiles, "max_lines": maxLines}), now)
		if err != nil {
			return err
		}
		seqs = append(seqs, s)
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	if c.obs != nil {
		c.obs.OnEvent(string(model.EventAutoMergeBoundsSet))
	}
	// The bounds are a routing input (R2): a bound change can move a
	// row's computed class (the diff_over condition) — re-derive every
	// non-terminal row through the R1 record path (the no-churn law
	// keeps the rows whose answer did not move silent; a board with no
	// routing is a no-op).
	if err := c.reevaluateBoardRouting(ctx, board, "bound-change"); err != nil {
		return nil, err
	}
	return c.GetBoard(ctx, board)
}
