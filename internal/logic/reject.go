// SPDX-License-Identifier: AGPL-3.0-only

package logic

import (
	"context"
	"database/sql"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// rejectCap bounds the mutation-rejected event: one per (board, actor,
// task, code) within the window. The cap is per identity and per code,
// so one task cannot flood the durable log under a retry storm while a
// different actor or a different code still each get their record.
const rejectCap = time.Minute

// rejectData is the mutation-rejected event payload: the attempted
// change (a summary) and the code the board refused with.
type rejectData struct {
	Attempted string `json:"attempted"`
	Code      string `json:"code"`
}

// rejectEvent writes the mutation-rejected event for a 409-class
// refusal (VERSION_CONFLICT, FORBIDDEN_TRANSITION, NOT_READY,
// CHILDREN_OPEN — the state-staleness class: the board's state blocks
// the attempt, and the agent can act on the reason) in the same pass as
// the refusal: the durable log answers what was attempted, by whom, and
// why the board said no. 401/403 never reach the engine (auth is
// refused before these paths), so the log records only real attempts. Writes are rate-capped by rejectCap; a suppressed repeat
// writes nothing. The refusal is the response and a failed event write
// never shadows it: telemetry failure leaves the refusal untouched.
// ponytail: the cap is in-memory on Core; a restart resets the window,
// so a storm spanning a restart writes at most one extra event per key.
func (c *Core) rejectEvent(ctx context.Context, board, key, actor, attempted string, err error) {
	me, ok := model.As(err)
	if !ok {
		return
	}
	switch me.Code {
	case model.CodeVersionConflict, model.CodeForbiddenTransition, model.CodeNotReady,
		model.CodeChildrenOpen, model.CodePRNotMerged:
	default:
		return
	}
	now := c.clock.Now()
	k := board + "|" + actor + "|" + key + "|" + me.Code
	c.rejectMu.Lock()
	if last, seen := c.rejectLast[k]; seen && now.Sub(last) < rejectCap {
		c.rejectMu.Unlock()
		return
	}
	c.rejectLast[k] = now
	c.rejectMu.Unlock()

	var (
		seq    int64
		taskID *int64
	)
	txErr := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, _, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		if key != "" {
			t, err := store.GetTaskByBoardKey(ctx, tx, board, key)
			if err != nil {
				return err
			}
			if t == nil {
				return nil // the task vanished under us: nothing to attach the refusal to
			}
			taskID = &t.ID
		}
		// An empty key (a creation refused before its key exists) writes a
		// board-level row: the refusal still happened, it just has no task.
		// store.AppendEvent direct: appendEventTx would force the task ID
		// non-nil.
		seq, err = store.AppendEvent(ctx, tx, b.Key, taskID, string(model.EventMutationRejected), actor, dataJSON(rejectData{Attempted: attempted, Code: me.Code}), now)
		return err
	})
	if txErr != nil {
		return
	}
	if c.obs != nil {
		c.obs.OnEvent(string(model.EventMutationRejected))
	}
	c.publishAfterCommit(ctx, []int64{seq})
}
