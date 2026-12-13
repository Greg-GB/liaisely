// SPDX-License-Identifier: AGPL-3.0-only

// ownerpush.go — the owner push channel's engine path (LIA-440,
// docs/llm-surfaces.md §4b): the board-visible audit of the
// opt-in delivery. The policy itself is a board-side component (the
// ownerpush package — it reads the durable event log, performs the
// webhook POST with the operator's target, and writes the record
// through the engine's paths here).
//
// What it needs from the engine is small and is this file:
//
//   - RecordOwnerPush: the audit trail of one performed delivery — one
//     activity-log event, the board as actor (PushActor), data {condition,
//     seq, mark?}. No version bump, no liveness, no roster gate: the
//     board's own act, like RecordAutoMerge.
//   - RecordOwnerPushFailed: the failing delivery's mark (the §4b law:
//     anything that can fail quietly must leave a board-visible mark) —
//     one activity-log event per rate-limited failure, same actor,
//     data {condition, seq, class}.
//   - OwnerPushFailedRecently: the rate limit's read — the mark's
//     emission is one per (board, task, trigger seq) per window, derived
//     from the durable log (no new state, so a restart cannot re-spam).
package logic

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// RecordOwnerPush appends the audit event of one performed owner push
// delivery (LIA-440): kind owner-push, actor PushActor, data {condition,
// seq, mark?}. The seq is the trigger event's seq — the durable in the log
// (it is the delivery's identity beside the act), and it is what the
// channel's resume cursor derives from. No version bump, no liveness, no
// roster gate (the board's own act).
func (c *Core) RecordOwnerPush(ctx context.Context, board, key string, rec model.OwnerPushRecord) error {
	if rec.Condition == "" {
		return model.BadRequest("owner push record: condition required")
	}
	if rec.Seq <= 0 {
		return model.BadRequest("owner push record: seq required (the trigger event's seq)")
	}
	var seqs []int64
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, _, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		t, err := store.GetTaskByBoardKey(ctx, tx, board, key)
		if err != nil {
			return model.Internalf("load task: %v", err)
		}
		if t == nil {
			return taskNotFound(board, key)
		}
		data := map[string]any{"condition": rec.Condition, "seq": rec.Seq}
		if rec.Mark != "" {
			data["mark"] = rec.Mark
		}
		seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventOwnerPush), model.PushActor,
			data, c.clock.Now())
		if err != nil {
			return err
		}
		seqs = append(seqs, seq)
		return nil
	})
	if err != nil {
		return err
	}
	c.publishAfterCommit(ctx, seqs)
	return nil
}

// RecordOwnerPushFailed appends the failing delivery's mark (LIA-440,
// the §4b law): kind owner-push-failed, actor PushActor, data
// {condition, seq, class}. The row is untouched (the delivery is an
// observation of the board's act, not a task change); the mark lives in
// the activity log, where every face reads it.
func (c *Core) RecordOwnerPushFailed(ctx context.Context, board, key string, rec model.OwnerPushFailedRecord) error {
	if rec.Condition == "" {
		return model.BadRequest("owner push failure record: condition required")
	}
	if rec.Seq <= 0 {
		return model.BadRequest("owner push failure record: seq required (the trigger event's seq)")
	}
	if rec.Class == "" {
		return model.BadRequest("owner push failure record: class required (the delivery failure class)")
	}
	var seqs []int64
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, _, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		t, err := store.GetTaskByBoardKey(ctx, tx, board, key)
		if err != nil {
			return model.Internalf("load task: %v", err)
		}
		if t == nil {
			return taskNotFound(board, key)
		}
		data := map[string]any{
			"condition": rec.Condition,
			"seq":       rec.Seq,
			"class":     rec.Class,
		}
		seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventOwnerPushFailed), model.PushActor,
			data, c.clock.Now())
		if err != nil {
			return err
		}
		seqs = append(seqs, seq)
		return nil
	})
	if err != nil {
		return err
	}
	c.publishAfterCommit(ctx, seqs)
	return nil
}

// OwnerPushFailedRecently reports whether a failing-delivery mark for
// (board, task, trigger seq) landed within `within` of the engine's
// clock (LIA-440, the mergeFailureQuietWindow precedent): the rate
// limit reads the durable log instead of keeping its own state, so it
// survives restarts and replay never diverges. The scan is bounded by
// the tail of the kind's stream (200 rows): a board that out-paces 200
// failure marks of other triggers inside one window could re-emit once
// (documented ceiling, the AutoMergeFailedRecently pattern).
// ponytail: bounded tail-of-kind scan, 200-row ceiling as documented.
func (c *Core) OwnerPushFailedRecently(ctx context.Context, board, key string, seq int64, within time.Duration) (bool, error) {
	evs, err := store.ListEventsFiltered(ctx, c.db, model.EventFilter{
		Board: board,
		Kind:  string(model.EventOwnerPushFailed),
		Tail:  200,
	})
	if err != nil {
		return false, model.Internalf("scan failure marks: %v", err)
	}
	now := c.clock.Now()
	for _, e := range evs {
		if e.TaskKey == nil || *e.TaskKey != key {
			continue
		}
		var data map[string]any
		if e.DataJSON != "" {
			if err := json.Unmarshal([]byte(e.DataJSON), &data); err != nil {
				continue
			}
		}
		if s, ok := data["seq"].(float64); !ok || int64(s) != seq {
			continue
		}
		if now.Sub(e.At) <= within {
			return true, nil
		}
	}
	return false, nil
}
