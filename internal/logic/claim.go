// SPDX-License-Identifier: AGPL-3.0-only

// claim.go — the claim contract: the loop primitive.
//
//	claim is idempotent: if the caller already holds an active task, return
//	that task (and refresh its TTL — claim doubles as the heartbeat).
//	Otherwise atomically claim the best ready task (priority desc, then
//	oldest created) and move it to the active status with a TTL.
//
// Reap: expired claims return to the ready role with a claim-expired event.
// Reaping runs LAZILY inside every write transaction on the board (so any
// mutation sees a fresh pool) plus a 60-second tick in server mode (see the
// api layer). Local mode is lazy-only, by design.
//
// No self-review (engine-enforced): a ready row carrying the "review"
// label is the cross-review convention's claimable review row, and the
// author of that row never claims their own review task. Claim and
// NextTask skip it silently for the author (peek and claim must agree
// about the next row); ClaimTask refuses it with FORBIDDEN, naming the
// fix (the other agent takes the row, or it is parked as stale). The law is author-scoped — a review row created by
// someone else is ordinary work for the others to pick up (the
// cross-review step of the usage skill documents the agent side).
package logic

import (
	"context"
	"database/sql"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// ReviewLabel is the label the cross-review convention attaches to a
// claimable review row (ready, priority 1, filed by the author of the
// work under review). It is the law's input: only a row carrying this
// label participates in the no-self-review check below.
const ReviewLabel = "review"

// isOwnReviewRow reports whether row is a review row authored by actor:
// the no-self-review law applies to that combination alone. A review
// row created by someone else is the reviewer's work to claim; a
// non-review row is ordinary work for whoever filed it. An empty actor
// never trips the law (the API faces always name one).
func isOwnReviewRow(row *store.TaskRow, actor string) bool {
	if actor == "" {
		return false
	}
	for _, l := range row.Labels {
		if l == ReviewLabel {
			return row.CreatedBy == actor
		}
	}
	return false
}

// Claim implements the idempotent claim:
//   - held=true  → the caller's existing task was returned (TTL refreshed)
//   - task=nil   → nothing ready (the agent should idle / event_wait)
//
// label is the optional selection filter (M12, LIA-246): when set, only
// ready rows carrying that label are candidates. It is a SELECTION
// change, not a new claim kind — every claim law (TTL, max_held,
// no-self-review, attempt ceiling, blockers) applies to the filtered
// path exactly as to the plain one, and rows without the label are
// invisible to the filtered claim (not examined, not mutated). An empty
// label is byte-for-byte today's behavior.
//
// caps is the optional capability filter (LIA-442): when non-empty, the
// ready pool is restricted to rows whose labels intersect the set — the
// same set-intersection law as the dispatcher's R4 capability routing
// (no new routing state). Rows outside the intersection are invisible
// (not examined, not mutated — the attempt ceiling's force-block never
// fires on them); no match = task: null, like the empty pool. An empty
// filter is byte-for-byte the unfiltered claim (priority desc, then
// oldest).
func (c *Core) Claim(ctx context.Context, board, actor, label string, caps []string) (*model.ClaimResult, error) {
	// The capability filter is normalized once, here (the root every
	// face routes through): the matching side is normalized, the task
	// labels stay authored content (exact match on the normalized side —
	// the R4 law). An empty token is a typo, refused at the same
	// boundary as every other capability write.
	if normalized, err := model.NormalizeCapabilities(caps); err != nil {
		return nil, model.New(model.CodeBadRequest, "caps: "+err.Error())
	} else {
		caps = normalized
	}
	var (
		out  *model.ClaimResult
		seqs []int64
	)
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		// The operator law (LIA-282): the operator is authority, not a
		// worker — claiming carries the TTL/heartbeat semantics of the
		// worker role, and an operator holds no row. Refused before the
		// liveness touch (operators take no part in it).
		if c.isOperatorActor(ctx, tx, actor) {
			return model.New(model.CodeForbidden,
				"operators do not claim: the operator token is authority, not a worker (claiming is the agent loop's primitive)")
		}
		b, wf, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		now := c.clock.Now()
		if err := c.touchAgentTx(ctx, tx, board, actor, now); err != nil {
			return err
		}
		if _, err := c.reapClaimsTx(ctx, tx, b, wf, now, &seqs); err != nil {
			return err
		}
		// 1. Held task → heartbeat (idempotent path).
		heldKey, err := store.HeldTaskOf(ctx, tx, board, actor, wf.Claim.To, now)
		if err != nil {
			return model.Internalf("held task lookup: %v", err)
		}
		if heldKey != "" {
			t, err := store.GetTaskByBoardKey(ctx, tx, board, heldKey)
			if err != nil || t == nil {
				return model.Internalf("held task %s vanished: %v", heldKey, err)
			}
			pm, err := c.planMove(ctx, tx, t, wf, t.Status, "", actor, now, moveOpts{})
			if err != nil {
				return err
			}
			if _, err := c.applyMoveTx(ctx, tx, b, t, pm, now); err != nil {
				return err
			}
			fresh, err := store.GetTaskByBoardKey(ctx, tx, board, heldKey)
			if err != nil || fresh == nil {
				return model.Internalf("reload held task: %v", err)
			}
			m, err := c.taskToModel(ctx, tx, fresh)
			if err != nil {
				return err
			}
			out = &model.ClaimResult{Task: m, Held: true}
			return nil
		}
		// 2. Best ready task: ListTasks already orders priority desc, then
		// created asc, then id; take the first whose blockers are all
		// terminal and which is unassigned.
		readySt, ok := wf.ByRole(model.RoleReady)
		if !ok {
			return model.Internalf("workflow has no ready role")
		}
		cands, _, err := store.ListTasks(ctx, tx, board, model.TaskFilter{Status: readySt.Key, Label: label, Caps: caps}, 1000, 0)
		if err != nil {
			return model.Internalf("list ready tasks: %v", err)
		}
		for _, cand := range cands {
			if isOwnReviewRow(cand, actor) {
				// No-self-review law: the author's own review row is
				// skipped, not fatal — the loop continues to the next
				// best candidate, as with any unclaimable row.
				continue
			}
			if err := c.blockersSatisfied(ctx, tx, cand, wf); err != nil {
				continue // still blocked; try the next best
			}
			if n, err := c.ceilingHit(ctx, tx, cand, wf); err != nil {
				return err
			} else if n > 0 {
				// Attempt ceiling (autonomy §4a): the row has flapped
				// past its board's max_attempts. The engine force-blocks
				// it [ops] and the loop moves on — a zombie must surface
				// to the owner, not be skipped into silence.
				if err := c.forceBlockCeilingTx(ctx, tx, b, wf, cand, n, now, &seqs); err != nil {
					return err
				}
				continue
			}
			pm, err := c.planMove(ctx, tx, cand, wf, wf.Claim.To, "", actor, now, moveOpts{})
			if err != nil {
				// A ready task we cannot claim (e.g. already assigned) is
				// skipped, not fatal: another ready task may be claimable.
				continue
			}
			seq, err := c.applyMoveTx(ctx, tx, b, cand, pm, now)
			if err != nil {
				return err
			}
			seqs = append(seqs, seq)
			if c.obs != nil {
				c.obs.OnClaim(board, actor)
			}
			fresh, err := store.GetTaskByBoardKey(ctx, tx, board, cand.Key)
			if err != nil || fresh == nil {
				return model.Internalf("reload claimed task: %v", err)
			}
			m, err := c.taskToModel(ctx, tx, fresh)
			if err != nil {
				return err
			}
			out = &model.ClaimResult{Task: m, Held: false}
			return nil
		}
		// 3. Nothing ready.
		out = &model.ClaimResult{Task: nil, Held: false}
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	return out, nil
}

// ClaimTask claims a SPECIFIC task (REST: POST .../tasks/{key}/claim).
//
// Semantics, mirroring the idempotent claim contract:
//
//  1. If the caller already holds an active task on the board, that task is
//     returned with held=true (heartbeat, TTL refreshed) — one-at-a-time.
//  2. Otherwise the named task must sit in the ready role with all blockers
//     terminal; it is claimed atomically (ready → active, TTL stamped).
//  3. Otherwise, if the named task has reached the board's attempt ceiling
//     (its claim-event count in the durable log is at least
//     claim.max_attempts), the engine force-blocks it [ops] — the attempt
//     ceiling, autonomy §4a — and returns the row's new blocked state
//     (held=false): the claim did not happen, the reason names the count.
//
// Errors: NOT_FOUND (no such task), NOT_READY (wrong status or live
// blockers), NOT_ASSIGNEE (a different agent already holds it — plan
// §5 assignee invariant), FORBIDDEN (the caller's own review row — the
// no-self-review law), plus the standard optimistic-concurrency and
// forbidden-transition codes.
func (c *Core) ClaimTask(ctx context.Context, board, key, actor string) (*model.ClaimResult, error) {
	var (
		out  *model.ClaimResult
		seqs []int64
	)
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		// The operator law (LIA-282): refused here too — an explicit
		// claim of a named task is the same worker act as the loop
		// claim.
		if c.isOperatorActor(ctx, tx, actor) {
			return model.Keyf(model.CodeForbidden,
				"operators do not claim: the operator token is authority, not a worker (claiming is the agent loop's primitive)", key)
		}
		b, wf, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		now := c.clock.Now()
		if err := c.touchAgentTx(ctx, tx, board, actor, now); err != nil {
			return err
		}
		if _, err := c.reapClaimsTx(ctx, tx, b, wf, now, &seqs); err != nil {
			return err
		}
		// 1. Held task → heartbeat (same idempotence as Claim).
		heldKey, err := store.HeldTaskOf(ctx, tx, board, actor, wf.Claim.To, now)
		if err != nil {
			return model.Internalf("held task lookup: %v", err)
		}
		if heldKey != "" {
			t, err := store.GetTaskByBoardKey(ctx, tx, board, heldKey)
			if err != nil || t == nil {
				return model.Internalf("held task %s vanished: %v", heldKey, err)
			}
			pm, err := c.planMove(ctx, tx, t, wf, t.Status, "", actor, now, moveOpts{})
			if err != nil {
				return err
			}
			if _, err := c.applyMoveTx(ctx, tx, b, t, pm, now); err != nil {
				return err
			}
			fresh, err := store.GetTaskByBoardKey(ctx, tx, board, heldKey)
			if err != nil || fresh == nil {
				return model.Internalf("reload held task: %v", err)
			}
			m, err := c.taskToModel(ctx, tx, fresh)
			if err != nil {
				return err
			}
			out = &model.ClaimResult{Task: m, Held: true}
			return nil
		}
		// 2. Claim the named task.
		t, err := store.GetTaskByBoardKey(ctx, tx, board, key)
		if err != nil {
			return model.Internalf("load task %s: %v", key, err)
		}
		if t == nil {
			return taskNotFound(board, key)
		}
		readySt, ok := wf.ByRole(model.RoleReady)
		if !ok {
			return model.Internalf("workflow has no ready role")
		}
		if t.Status != readySt.Key {
			return model.Keyf(model.CodeNotReady,
				"task "+key+" is in "+t.Status+"; claimable from "+readySt.Key+" only", key)
		}
		if err := c.blockersSatisfied(ctx, tx, t, wf); err != nil {
			return err
		}
		if isOwnReviewRow(t, actor) {
			// No-self-review law, explicit path: an explicit self-claim
			// is refused (the loop path skips silently), with the fix
			// named.
			return model.Keyf(model.CodeForbidden,
				"self-review refused: task "+key+" is a \""+ReviewLabel+"\" row you created; the cross-review law is engine-enforced — the other agent claims it, or park it with a reason if the work it reviews is already done", key)
		}
		if n, err := c.ceilingHit(ctx, tx, t, wf); err != nil {
			return err
		} else if n > 0 {
			// Attempt ceiling (autonomy §4a): the row has flapped past
			// its board's max_attempts. The engine force-blocks it [ops]
			// inside this same transaction and returns the row's new
			// state (blocked, the reason naming the count): the claim
			// did not happen, and the board now shows why.
			if err := c.forceBlockCeilingTx(ctx, tx, b, wf, t, n, now, &seqs); err != nil {
				return err
			}
			fresh, err := store.GetTaskByBoardKey(ctx, tx, board, key)
			if err != nil || fresh == nil {
				return model.Internalf("reload force-blocked task: %v", err)
			}
			m, err := c.taskToModel(ctx, tx, fresh)
			if err != nil {
				return err
			}
			out = &model.ClaimResult{Task: m, Held: false}
			return nil
		}
		pm, err := c.planMove(ctx, tx, t, wf, wf.Claim.To, "", actor, now, moveOpts{})
		if err != nil {
			return err
		}
		seq, err := c.applyMoveTx(ctx, tx, b, t, pm, now)
		if err != nil {
			return err
		}
		seqs = append(seqs, seq)
		if c.obs != nil {
			c.obs.OnClaim(board, actor)
		}
		fresh, err := store.GetTaskByBoardKey(ctx, tx, board, key)
		if err != nil || fresh == nil {
			return model.Internalf("reload claimed task: %v", err)
		}
		m, err := c.taskToModel(ctx, tx, fresh)
		if err != nil {
			return err
		}
		out = &model.ClaimResult{Task: m, Held: false}
		return nil
	})
	if err != nil {
		c.rejectEvent(ctx, board, key, actor, "claim", err)
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	return out, nil
}

// reapClaimsTx syncs the board's awaiting-merge marks and returns its
// EXPIRED claims to the ready role — skipping the ones whose claims are
// exempt (M12, LIA-218, docs/llm-surfaces.md §5): a merge-waiting row
// (an active-status row whose kind "pr" artifact's poller fact observes
// the open state) does not lapse while it waits on the owner's merge.
// Returns the number of claims reaped. Called inside the caller's write
// transaction; seqs are collected so the long-poll bus is published only
// after commit.
func (c *Core) reapClaimsTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, wf *model.Workflow, now time.Time, seqs *[]int64) (int, error) {
	// The sync first, in the same transaction: the reap's skip check
	// must see the marks the current facts imply, so a waiting row is
	// never reaped in a pass — even if its stored expiry already passed
	// (the mark may be set by this very pass: a heartbeat whose own
	// write transaction carries an open-PR fact stands the row).
	if err := c.syncAwaitingMergeTx(ctx, tx, b, wf, now, seqs); err != nil {
		return 0, err
	}
	expires, err := store.ExpiredClaims(ctx, tx, b.Key, wf.Claim.To, now)
	if err != nil {
		return 0, model.Internalf("reap: %v", err)
	}
	reaped := 0
	// reapOne writes one reaped claim (the TTL pass and the LIA-464
	// liveness advance share the write; the event data differs).
	reapOne := func(t *store.TaskRow, data map[string]any) error {
		empty := ""
		zero := time.Time{}
		if err := store.UpdateStatus(ctx, tx, t.ID, store.StatusPatch{
			Status: wf.Claim.From, Assignee: &empty, ClaimExpiresAt: &zero,
			Actor: boardActor, Now: now,
		}); err != nil {
			return model.Internalf("reap %s: %v", t.Key, err)
		}
		seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventClaimExpired), boardActor,
			data, now)
		if err != nil {
			return err
		}
		*seqs = append(*seqs, seq)
		if c.obs != nil {
			// The reaper is the system: its transitions are attributed to
			// the "board" agent (plan M7 §4.3, D2).
			c.obs.OnTransition(boardActor, t.Status, wf.Claim.From)
			c.obs.OnEvent(string(model.EventClaimExpired))
		}
		return nil
	}
	for _, t := range expires {
		if t.AwaitingMergeSince != nil {
			// Exempt: the row is parked on the owner's merge. The claim
			// does not lapse; the stored expiry stands for the moment
			// the exemption ends.
			continue
		}
		if err := reapOne(t, map[string]any{"task": t.Key, "assignee": t.Assignee}); err != nil {
			return 0, err
		}
		reaped++
	}

	// LIA-464 — the liveness advance: a claim whose registered process
	// is DEAD on the board host lapses now — the next tick, not the
	// TTL. The probe may advance a lapse, never extend one: an alive
	// or unknown PID changes nothing the TTL does not already do.
	// Fail-closed: an unregistered assignee (host '' / pid 0), a
	// different host, or an unknown probe state leaves the TTL path
	// byte-identical. The merge-wait exemption stands (a dead agent's
	// merge is the owner's queue, not the agent's process).
	candidates, err := store.UnexpiredClaims(ctx, tx, b.Key, wf.Claim.To, now)
	if err != nil {
		return 0, model.Internalf("reap liveness: %v", err)
	}
	for _, t := range candidates {
		if t.AwaitingMergeSince != nil {
			continue
		}
		if c.liveness == nil {
			break // no probe wired (the fixtures): the TTL path stands
		}
		ag, err := store.GetAgent(ctx, tx, t.Assignee)
		if err != nil {
			return 0, model.Internalf("reap liveness agent %s: %v", t.Assignee, err)
		}
		if ag == nil || c.liveness(ag.Host, ag.PID) != LivenessDead {
			continue
		}
		if err := reapOne(t, map[string]any{"task": t.Key, "assignee": t.Assignee, "reason": "liveness"}); err != nil {
			return 0, err
		}
		reaped++
	}
	return reaped, nil
}
