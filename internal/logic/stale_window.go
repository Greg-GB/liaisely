// SPDX-License-Identifier: AGPL-3.0-only

// stale_window.go — the board's roster stale window (roster hygiene):
// the aging threshold who/roster reads against. A row with no touch in
// the window reads `stale` (old, not just silent) — distinct from
// `dead` (the 5-minute liveness reading). 0 = inherit the engine
// default (30 days), the same 0 = inherit pattern as the board's input
// cap, retention, and automerge bounds. No row is ever deleted for the
// reading: stale is information, the operator prunes.
package logic

import (
	"context"
	"database/sql"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// SetStaleWindow replaces the board's roster stale window in seconds
// (operator-class only, the same class law as the workflow's gate field
// and the automerge bounds): the agent class is refused with FORBIDDEN
// before any write, and no event is written; the refusal leaves no trace
// but itself. An operator-class write is live: the next who/roster read
// uses the new window, no restart.
//
// 0 clears the board back to the engine default (30 days); a negative
// value is a client error (the engine never stores a value the reading
// cannot use).
func (c *Core) SetStaleWindow(ctx context.Context, board string, seconds int, actor string, caller model.CallerClass) (*model.Board, error) {
	if seconds < 0 {
		return nil, model.BadRequest("stale window must be 0 (inherit the 30-day default) or a positive number of seconds")
	}
	if caller == model.CallerAgent {
		return nil, model.New(model.CodeForbidden, "the board's stale window is operator-only (it is a reading law, not a work act — set it from the operator surface, e.g. the local CLI)")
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
		if err := store.SetBoardStaleWindow(ctx, tx, board, int64(seconds)); err != nil {
			return model.Internalf("set board stale window: %v", err)
		}
		s, err := store.AppendEvent(ctx, tx, board, nil, string(model.EventStaleWindowSet), actor,
			dataJSON(map[string]any{"field": "stale_window", "seconds": seconds}), now)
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
		c.obs.OnEvent(string(model.EventStaleWindowSet))
	}
	return c.GetBoard(ctx, board)
}
