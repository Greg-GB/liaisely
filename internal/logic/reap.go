// SPDX-License-Identifier: AGPL-3.0-only

// reap.go — the server-mode TTL reaper tick.
//
// Claims are reaped LAZILY inside every write transaction (see
// reapClaimsTx in claim.go), which is what local mode runs. In server mode
// there may be no traffic for a while, and an expired claim should still
// return to the ready pool on schedule — so the api layer additionally
// calls ReapAll on a 60-second tick (plan §19). ReapAll is the same law,
// just driven by the clock instead of by a request: one transaction per
// board, events and reflexes included, published to the bus after commit.
package logic

import (
	"context"
	"database/sql"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// ReapAll sweeps every board for expired claims and returns them to the
// ready role. A merge-waiting row — an active-status row whose kind "pr"
// artifact's poller fact observes the open state (M12, LIA-218) — is
// exempt: its claim does not lapse while it waits on the owner's merge.
// Returns the total number of claims reaped. It is safe to call on a tight
// cadence: a board with nothing expired costs one cheap SELECT per tick.
func (c *Core) ReapAll(ctx context.Context) (int, error) {
	boards, err := store.ListBoards(ctx, c.db)
	if err != nil {
		return 0, model.Internalf("list boards: %v", err)
	}
	reaped := 0
	for _, b := range boards {
		n, err := c.reapBoard(ctx, b.Key)
		if err != nil {
			// Board context on the error (G5, LIA-263): the job's log
			// line carries the error, so every per-board failure names
			// its board.
			return reaped, model.Internalf("board %s: %v", b.Key, err)
		}
		reaped += n
	}
	// LIA-465 (docs/engine-features.md): stamp the tick for the health
	// probe's reaper check (process state, not board state).
	c.lastReap.Store(time.Now().UTC().UnixNano())
	return reaped, nil
}

// reapBoard reaps one board's expired claims inside a single write
// transaction and publishes the resulting events after commit.
func (c *Core) reapBoard(ctx context.Context, boardKey string) (int, error) {
	var (
		n    int
		seqs []int64
	)
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, wf, err := c.boardAndWorkflow(ctx, tx, boardKey)
		if err != nil {
			return err
		}
		now := c.clock.Now()
		// The count comes from the reap itself (M12, LIA-218): the
		// awaiting-merge exemption means a pre-count would report rows
		// that stand, not rows that were returned to the pool.
		m, err := c.reapClaimsTx(ctx, tx, b, wf, now, &seqs)
		n = m
		return err
	})
	if err != nil {
		return 0, err
	}
	c.publishAfterCommit(ctx, seqs)
	return n, nil
}

// ReapInterval is the server-mode reaper tick period (plan §19: 60 s).
const ReapInterval = 60 * time.Second
