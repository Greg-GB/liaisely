// SPDX-License-Identifier: AGPL-3.0-only

// automerge.go — the auto-merge policy's engine path (M11, LIA-130,
// docs/llm-surfaces.md §5, docs/github-integration.md §9).
//
// The policy itself is a board-side component (the ghpoll package — it
// reads GitHub and performs the merge with the operator's GitHub
// credential, single-credential mode, LIA-208).
// What it needs from the engine is small and is this file:
//
//   - ActiveStatus: the board's active status key (the workflow's claim
//     target — the role where work is done and the row awaits the
//     merge). The policy is workflow-agnostic: it never names a status
//     key.
//   - RecordAutoMerge: the audit trail of a performed auto-merge — one
//     activity-log event, the board as actor (MergeActor), the PR ref
//     joined to a kind="pr" artifact (the same identity law as a
//     PR-fact report: the artifact is the PR's identity, the record the
//     act beside it). The merge act also clears the row's
//     last-gate-refusal mark (M13, LIA-367) when one is set: the row is
//     no longer waiting on the gates.
//   - RecordGateRefusal: the row's last-gate-refusal mark (M13,
//     LIA-367) — the board-visible trace of why the row waits in the
//     owner's merge queue (the refusing gate's reason string, written
//     by the policy's sweep, no-churn: only a changed reason writes).
//
// RecordAutoMerge is a board-side path like ReportPollerPRFact: the
// caller is a trusted in-process component, not a face — no roster
// gate, no liveness touch, no task mutation (no version bump, no
// updated_at: the audit event is an observation of a board act, not a
// task change). The wake the act deserves rides the companion pr-fact
// event (the merged observation the policy reports through
// ReportPollerPRFact).
package logic

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// ActiveStatus returns the board's active status key — the workflow's
// claim target (W1Default: "in_progress"). The auto-merge policy gates on
// it: a row merges only while it sits in the active role (work done,
// awaiting the merge), never in review, never in a terminal role.
func (c *Core) ActiveStatus(ctx context.Context, board string) (string, error) {
	_, wf, err := c.boardAndWorkflow(ctx, c.db, board)
	if err != nil {
		return "", err
	}
	return wf.Claim.To, nil
}

// ReviewStatus returns the board's review status key (the workflow's
// review-role status), or "" when the workflow has no review role.
// R4 of the review-rules rollout reads it: the review-role admission
// (merge-then-approve for agent-class rows) is only possible where the
// board's workflow HAS a review role (a workflow without one has no
// review rows to admit — the role gate's active-only law stands).
func (c *Core) ReviewStatus(ctx context.Context, board string) (string, error) {
	_, wf, err := c.boardAndWorkflow(ctx, c.db, board)
	if err != nil {
		return "", err
	}
	if st, ok := wf.ByRole(model.RoleReview); ok {
		return st.Key, nil
	}
	return "", nil
}

// AutoMergeProof returns the board's auto-merge proof mode (M13,
// LIA-368): "bar" when the board does not set auto_merge.proof (the
// default — today's law: an absent check run is a refusal), or the
// board's explicit "relaxed" (the absent check run is tolerated — see
// model.AutoMergeConf).
func (c *Core) AutoMergeProof(ctx context.Context, board string) (string, error) {
	_, wf, err := c.boardAndWorkflow(ctx, c.db, board)
	if err != nil {
		return "", err
	}
	if wf.AutoMerge.Proof == "" {
		return model.AutoMergeProofBar, nil
	}
	return wf.AutoMerge.Proof, nil
}

// AutoMergeBoardOff returns the board's per-board auto-merge posture
// (LIA-968): true only when the board's workflow explicitly disables
// auto-merge (auto_merge.enabled=false). Absent and true inherit the
// server-wide posture — see model.AutoMergeConf.
func (c *Core) AutoMergeBoardOff(ctx context.Context, board string) (bool, error) {
	_, wf, err := c.boardAndWorkflow(ctx, c.db, board)
	if err != nil {
		return false, err
	}
	return wf.AutoMerge.BoardOff(), nil
}

// autoMergeConfsEqual says whether two auto-merge settings are the
// same (the SetWorkflow operator-only diff check's comparison: the
// proof mode AND the per-board posture — both are gate decisions, and
// an agent-class edit that changes either is refused).
func autoMergeConfsEqual(a, b model.AutoMergeConf) bool {
	if a.Proof != b.Proof {
		return false
	}
	if (a.Enabled == nil) != (b.Enabled == nil) {
		return false
	}
	return a.Enabled == nil || *a.Enabled == *b.Enabled
}

// RecordAutoMerge appends the audit event of one performed auto-merge
// (M11, LIA-130): kind auto-merge, actor MergeActor, data {pr,
// merge_commit, changed_files, diff_lines}. The ref must match a
// kind="pr" artifact on the task — a merge the task never declared is
// refused (400), so the audit log never carries a PR the row does not
// own. No version bump, no liveness, no roster gate (the board's own
// act); the policy merges a PR once (GitHub refuses the second merge),
// so the log carries one auto-merge event per merged PR.
func (c *Core) RecordAutoMerge(ctx context.Context, board, key string, rec model.AutoMergeRecord) error {
	if rec.PR == "" {
		return model.BadRequest("auto-merge record: pr ref required (must match a kind=\"pr\" artifact on the task)")
	}
	if rec.MergeCommit == "" {
		return model.BadRequest("auto-merge record: merge_commit required (the merge evidence)")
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
			"pr":            rec.PR,
			"merge_commit":  rec.MergeCommit,
			"changed_files": rec.ChangedFiles,
			"diff_lines":    rec.DiffLines,
		}
		// proof (M13, LIA-368): which proof backed the merge — "bar"
		// (a green check run) or "relaxed" (absent, tolerated by the
		// board's explicit setting). Absent pre-field records.
		if rec.Proof != "" {
			data["proof"] = rec.Proof
		}
		// role (R4 of the review-rules rollout): the row's status at the
		// act — the active role (pre-R4: every merge) or the review role
		// (the agent-class admission, merge-then-approve). Absent
		// pre-field records.
		if rec.Role != "" {
			data["role"] = rec.Role
		}
		// The artifact join (the PR-fact identity law, mirrored): the
		// record's ref must match a kind="pr" artifact on the
		// transaction-fresh row.
		for _, a := range t.Artifacts {
			if a.Kind == "pr" && a.Ref == rec.PR {
				seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventAutoMerge), model.MergeActor,
					data, c.clock.Now())
				if err != nil {
					return err
				}
				seqs = append(seqs, seq)
				// The merge act clears the last-gate-refusal mark (M13,
				// LIA-367): the row is no longer waiting on the gates,
				// so the reason it waited is no longer the row's state.
				// Only a marked row is cleared (no-churn: an unmarked
				// merge writes nothing to the task row — the record
				// stays an observation of the act).
				if t.LastGateRefusal != nil {
					empty := ""
					if err := store.SetLastGateRefusal(ctx, tx, t.ID, &empty, c.clock.Now()); err != nil {
						return err
					}
				}
				return nil
			}
		}
		return model.BadRequest(fmt.Sprintf(
			"pr %s is not a kind=\"pr\" artifact on task %s — the artifact field is the PR's identity (set it with task patch)", rec.PR, key))
	})
	if err != nil {
		return err
	}
	c.publishAfterCommit(ctx, seqs)
	return nil
}

// RecordGateRefusal writes the row's last-gate-refusal mark (M13,
// LIA-367): the auto-merge policy's last refusal reason for the row —
// the board-visible trace of why the row waits in the owner's merge
// queue (rendered beside awaiting_merge_since on the board page),
// instead of living only in the policy's debug log on the deploy host.
//
// The no-churn law: the write happens only when the stored reason
// DIFFERS from the new one — an identical-value sweep writes nothing
// (no version bump, no updated_at, no conflict with the agent's
// optimistic concurrency; the sweep re-evaluates every interval, so a
// write per sweep would churn the version under the agent's reads).
//
// The mark belongs to the WAITING row: it is written only while the row
// sits in the board's ACTIVE role (the merge queue). A refusal on a row
// outside the active role is a log line only — that row is not waiting
// on the merge, and its mark's clear is the move's job (leaving the
// active role, the same clear path as the awaiting-merge mark).
//
// The mark CHANGE is one gate-refusal event (M13, LIA-495): the
// durable audit trail of why the row waited in the owner's merge queue
// — it survives the merge act (which clears the mark and writes no
// event of its own for it). The no-churn law stands: an identical
// stored reason writes neither mark nor event. Board-written, read-only
// for agents: this path (the policy's sweep) is the only writer of the
// mark and of the gate-refusal event; both are attributed board-merge
// (SetLastGateRefusal's updated_by, the event's actor).
func (c *Core) RecordGateRefusal(ctx context.Context, board, key, pr, reason string) error {
	if reason == "" {
		return model.BadRequest("gate refusal record: reason required")
	}
	var seqs []int64
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, wf, err := c.boardAndWorkflow(ctx, tx, board)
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
		// The merge queue (R4 of the review-rules rollout): the active
		// role, plus the review role for a row whose recorded review
		// decision (R1) is the AGENT class — those rows are admitted to
		// the auto path, so a gate refusal on one is queue-state too
		// (the board-visible mark, like the active row's). A review row
		// the role gate refuses (the human and none classes, a row with
		// no recorded decision) is NOT in the queue: its stall is a
		// review stall, and the attention sweep's review marks are its
		// visibility (a standing refusal mark on every non-agent review
		// row would be spam, not state).
		if t.Status != wf.Claim.To {
			reviewSt, hasReview := wf.ByRole(model.RoleReview)
			if !hasReview || t.Status != reviewSt.Key || taskDecisionClass(t) != model.ReviewClassAgent {
				return nil // not in the merge queue: the mark stays cleared
			}
		}
		if t.LastGateRefusal != nil && *t.LastGateRefusal == reason {
			return nil // no-churn: the stored reason is the new one
		}
		if err := store.SetLastGateRefusal(ctx, tx, t.ID, &reason, c.clock.Now()); err != nil {
			return err
		}
		seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventGateRefusal), model.MergeActor,
			map[string]any{
				"pr":     pr,
				"reason": reason,
			}, c.clock.Now())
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

// RecordAutoMergeFailed records a merge attempt's failure as the
// attention-only event (M12, LIA-239): the audit trail gets one row
// (actor the poller — it is the observation, not the act) and the task
// row is untouched — no fact, no version bump, no wake. The failed
// merge's degradation law stands: the row stays in the owner's queue
// exactly as it always did; the event is the queue-visible trace.
func (c *Core) RecordAutoMergeFailed(ctx context.Context, board, key string, rec model.AutoMergeFailedRecord) error {
	if rec.PR == "" {
		return model.BadRequest("auto-merge failure record: pr ref required")
	}
	if rec.Class == "" {
		return model.BadRequest("auto-merge failure record: class required (the merger's failure class)")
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
		seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventAutoMergeFailed), model.PollerActor,
			map[string]any{
				"pr":    rec.PR,
				"class": rec.Class,
			}, c.clock.Now())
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

// AutoMergeFailedRecently reports whether an auto-merge-failed
// attention event for (board, pr, class) landed within `within` of the
// engine's clock (M12, LIA-239): the rate limit reads the durable log
// instead of keeping its own state, so it survives restarts and replay
// never diverges. The scan is bounded by the tail of the kind's stream
// (200 rows): a board that out-paces 200 failures of other PRs inside
// one window could re-emit once (documented ceiling; upgrade path: a
// (kind, pr, class) index on the log).
// ponytail: bounded tail-of-kind scan, 200-row ceiling as documented.
func (c *Core) AutoMergeFailedRecently(ctx context.Context, board, pr, class string, within time.Duration) (bool, error) {
	evs, err := store.ListEventsFiltered(ctx, c.db, model.EventFilter{
		Board: board,
		Kind:  string(model.EventAutoMergeFailed),
		Tail:  200,
	})
	if err != nil {
		return false, model.Internalf("scan failure events: %v", err)
	}
	deadline := c.clock.Now().Add(-within)
	for i := range evs {
		if !evs[i].At.After(deadline) {
			continue
		}
		d, err := evs[i].Data()
		if err != nil {
			continue
		}
		m, _ := d.(map[string]any)
		if m["pr"] == pr && m["class"] == class {
			return true, nil
		}
	}
	return false, nil
}
