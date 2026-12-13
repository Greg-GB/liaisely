// SPDX-License-Identifier: AGPL-3.0-only

// ceiling.go — the attempt ceiling (M11, LIA-121,
// docs/llm-surfaces.md §4a): the per-board max_attempts that turns an
// un-doable flapping row — claim, lapse, re-claim, forever, by any agent —
// into a human decision.
//
// The law:
//   - the counter is DERIVED from the durable event log: the task's
//     claim-grant events (store.CountClaimEventsPostReset) after its
//     newest ceiling-reset event — replayable, no new state. Heartbeats
//     record no event and re-arms write their own kinds, so the count is
//     attempts, not activity;
//   - once the counter reaches the board's max_attempts, the NEXT claim
//     attempt — explicit (ClaimTask) or the loop's (Claim) — makes the
//     engine force-move the row to the blocked role with the [ops] label
//     and a reason that names the attempt count: a reflex move by the
//     system actor (boardActor), on the dependency-release precedent. The
//     loop force-blocks the row and moves on to the next candidate — a
//     zombie must surface, not be skipped into silence;
//   - the count is MONOTONIC WITHIN ITS EPOCH (the pinned re-arm
//     semantics): an unblocked row keeps it, so a ceiling row force-blocks
//     again on its next claim. The human's "resume" decision has an
//     expression: the operator-class ceiling-reset verb (ResetAttemptCeiling,
//     LIA-449) — a durable ceiling-reset event that starts a new counting
//     epoch, the count deriving past it (the replay law: a replay after
//     the reset reproduces the post-reset count). The other human decision
//     is to end the row (done/cancelled with the learning in the note);
//   - unset (max_attempts = 0) = off: unbounded attempts, the pre-LIA-121
//     behavior.
package logic

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// OpsLabel is the label the ops-task convention (AGENTS.md, M9 D6)
// attaches to a row that waits on a human action — one glance shows which
// rows wait on a human.
const OpsLabel = "ops"

// ceilingHit returns the task's claim-event count (after its newest
// ceiling-reset event — the reset epoch) when a claim attempt on it would
// exceed the board's attempt ceiling, or 0 when the ceiling is off
// (max_attempts = 0) or not yet reached.
func (c *Core) ceilingHit(ctx context.Context, tx *sql.Tx, t *store.TaskRow, wf *model.Workflow) (int, error) {
	max := wf.Claim.MaxAttempts
	if max == 0 {
		return 0, nil
	}
	n, err := store.CountClaimEventsPostReset(ctx, tx, t.ID)
	if err != nil {
		return 0, model.Internalf("count claim events on "+t.Key+": %v", err)
	}
	if n < max {
		return 0, nil
	}
	return n, nil
}

// ceilingReason is the deterministic force-block reason; it names the
// attempt count (the §4a law) and the epoch semantics (monotonic within
// the epoch; the operator's ceiling-reset starts the next one).
func ceilingReason(count, max int) string {
	return fmt.Sprintf("attempt ceiling: %d claims on this row (max_attempts %d); "+
		"force-blocked by the engine (autonomy §4a) — a human decision is required; "+
		"the count is monotonic within its epoch: unblocking does not reset it "+
		"(the operator's ceiling-reset verb starts a new one)", count, max)
}

// forceBlockCeilingTx force-moves an at-ceiling ready row to the blocked
// role with the [ops] label: one reflex move by the system actor, the
// reason naming the attempt count. It is the engine's side of "on exceed
// the engine force-moves the row"; the caller reports the outcome (the
// loop skips on, the explicit claim returns the row's new state).
func (c *Core) forceBlockCeilingTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, wf *model.Workflow, t *store.TaskRow, count int, now time.Time, seqs *[]int64) error {
	blockedSt, ok := wf.ByRole(model.RoleBlocked)
	if !ok {
		return model.Internalf("workflow has no blocked role")
	}
	pm, err := c.planMove(ctx, tx, t, wf, blockedSt.Key, ceilingReason(count, wf.Claim.MaxAttempts), boardActor, now, moveOpts{isReflex: true})
	if err != nil {
		return err
	}
	labels := append([]string(nil), t.Labels...)
	hasOps := false
	for _, l := range labels {
		if l == OpsLabel {
			hasOps = true
		}
	}
	if !hasOps {
		labels = append(labels, OpsLabel)
	}
	pm.patch.Labels = &labels
	seq, err := c.applyMoveTx(ctx, tx, b, t, pm, now)
	if err != nil {
		return err
	}
	*seqs = append(*seqs, seq)
	return nil
}

// ResetAttemptCeiling is the operator's attempt-ceiling reset (LIA-449,
// docs/llm-surfaces.md §4a): the human "resume" decision on a row the
// engine force-blocked at the ops ceiling.
//
// The class law (the pre-end gate field's, docs/engine-law.md §4):
// an agent-class caller is refused with FORBIDDEN before any write, leaving
// no trace but the refusal — the reset is a human authority's call, and a
// client never decides the law.
//
// The durable act: one ceiling-reset event carrying the actor and a
// required reason note. The counter is derived, so the event is the whole
// state change — no baseline to store. The replay law is the reset epoch:
// the count derives from claim-grant events AFTER the row's newest
// ceiling-reset event, so a replay after the reset reproduces the
// post-reset count, and the gapless/replay integrity checks see a plain
// log entry.
//
// The verb changes no status: a force-blocked row stays blocked until the
// operator unblocks it (unblock is the status verb; reset is the counter
// verb), and the next claim after the re-arm sees the fresh epoch.
func (c *Core) ResetAttemptCeiling(ctx context.Context, board, key, reason string, actor string, caller model.CallerClass) (*model.Task, error) {
	if caller == model.CallerAgent {
		return nil, model.New(model.CodeForbidden, "the attempt-ceiling reset is operator-only (set it from the operator surface, e.g. the local CLI)")
	}
	if reason = strings.TrimSpace(reason); reason == "" {
		return nil, model.New(model.CodeBadRequest, "ceiling-reset: a reason note is required")
	}
	now := c.clock.Now()
	var out *model.Task
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, _, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		t, err := store.GetTaskByBoardKey(ctx, tx, board, key)
		if err != nil {
			return err
		}
		if t == nil {
			return taskNotFound(board, key)
		}
		if err := c.touchAgentTx(ctx, tx, board, actor, now); err != nil {
			return err
		}
		if _, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventCeilingReset), actor, map[string]any{"note": reason}, now); err != nil {
			return err
		}
		out, err = c.taskToModel(ctx, tx, t)
		return err
	})
	return out, err
}
