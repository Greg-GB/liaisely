// SPDX-License-Identifier: AGPL-3.0-only

// reviewdecision.go — the review-decision record (the review-rules
// rollout, R1; LIA-724, docs/review-rules.md).
//
// The record answers the question the board could not answer before:
// WHY is this row review-gated — and, for the rows that are not, that
// no review is required. It is the transparency half of the rollout:
// the routing that FILLS the record (R2) and the reflexes that MAINTAIN
// it (R3) build on this path; nothing in R1 changes any gate's
// behavior (the gate law stays byte-for-byte — a row with no recorded
// decision behaves exactly as it does today).
//
// The law:
//
//   - the field is board-written: no face (CLI/REST/MCP/A2A) sets it
//     directly — the write-class law, the same as awaiting_merge_since
//     and last_gate_refusal. This path is a trusted in-process
//     component's (the routing, the reflexes, the owner's naming)
//     engine path, like RecordGateRefusal and ReportPollerPRFact.
//   - the closed class vocabulary: "none" (no review required — the
//     default), "agent" (a live non-assignee reviewer-role agent
//     approves), "human" (the operator/owner principal approves).
//     agent and human require a named reviewer; none requires none
//     (a named reviewer on a none-class row is a contradiction the
//     write refuses).
//   - the transparency law: a decision without a reason is refused.
//     Every recorded decision answers why (the rule that fired, the
//     reflex that re-picked, the owner's naming).
//   - the no-churn law: an identical decision (class + reviewer +
//     reason + rule; the timestamps and the setter are the moment's
//     metadata, not the decision) writes nothing — no field write, no
//     version bump, no event. The change is the record.
//   - a terminal row carries no decision: the gate is gone, and the
//     record is about the gate (NOT_READY — the row's state cannot
//     hold the decision). A decision recorded before the row ends
//     STAYS on the row (the record is the audit: how the row was
//     gated is part of what the row was).
//
// The event (kind "review-decision") is attention-only: no wake (the
// dispatcher's rule set is a closed vocabulary; this kind is in none
// of its triggers), no version bump of its own (the field write
// carries the row change).
package logic

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// reviewDecisionClasses is the closed vocabulary the record accepts.
var reviewDecisionClasses = map[string]bool{
	"none":  true,
	"agent": true,
	"human": true,
}

// ReviewDecision is the review-decision record for one row (R1).
// The caller supplies the decision's substance (class, reviewer,
// reason, rule); the path stamps the moment (DecidedAt, the engine
// clock) and the setter (DecidedBy, the caller's identity).
//
//   - RecordReviewDecision writes it (board path; no face calls it):
//     the routing (R2), the reflexes (R3), and the owner's naming.
//   - ClearReviewDecision writes back to "no decision recorded" (the
//     field nils, the no-churn law stands: clearing an already-empty
//     field writes nothing).
func (c *Core) RecordReviewDecision(ctx context.Context, board, key string, d model.ReviewDecision, actor string) error {
	if !reviewDecisionClasses[d.Class] {
		return model.BadRequest("review-decision: class must be \"none\", \"agent\" or \"human\" (got " + quote(d.Class) + ")")
	}
	if (d.Class == "agent" || d.Class == "human") && d.Reviewer == "" {
		return model.BadRequest("review-decision: the " + d.Class + " class requires a named reviewer")
	}
	if d.Class == "none" && d.Reviewer != "" {
		return model.BadRequest("review-decision: the none class carries no reviewer (a named reviewer contradicts the class)")
	}
	if d.Reason == "" {
		return model.BadRequest("review-decision: a decision without a reason is not a decision (the transparency law)")
	}
	d.DecidedAt = c.clock.Now()
	d.DecidedBy = actor
	return c.writeReviewDecision(ctx, board, key, &d)
}

// ClearReviewDecision removes the row's decision (back to the
// pre-routing world: the reviewer field alone decides the gate). The
// no-churn law: a row with no recorded decision writes nothing.
func (c *Core) ClearReviewDecision(ctx context.Context, board, key, actor string) error {
	return c.writeReviewDecision(ctx, board, key, nil)
}

// writeReviewDecision is the shared write path: load, no-churn check,
// field write (version bump), event, publish. decision nil = clear.
func (c *Core) writeReviewDecision(ctx context.Context, board, key string, decision *model.ReviewDecision) error {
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
		// The terminal law: the gate is gone, the record is about the
		// gate — a terminal row cannot take a decision (and a clear on
		// a terminal row is a no-op: there is nothing to clear).
		if st, ok := wf.Status(t.Status); ok && st.Role == model.RoleEnd {
			if decision == nil {
				return nil // nothing recorded, nothing to clear
			}
			return model.Keyf(model.CodeNotReady,
				"task "+key+" is terminal — the gate is gone; a terminal row carries no review decision", key)
		}
		seq, err := c.writeDecisionTx(ctx, tx, b, t, decision, c.clock.Now())
		if err != nil {
			return err
		}
		if seq > 0 {
			seqs = append(seqs, seq)
		}
		return nil
	})
	if err != nil {
		return err
	}
	c.publishAfterCommit(ctx, seqs)
	return nil
}

// writeDecisionTx is the in-transaction write path (the sweep's reflexes
// write through it inside their own transaction, where the standalone
// writeReviewDecision's own-transaction shape cannot run): the no-churn
// law, the field write (version bump), and the review-decision event. It
// returns the event's seq (0 when the no-churn law stood: identical
// substance writes nothing — no field, no version, no event). decision
// nil = clear. The terminal law is the caller's (the reflexes never
// touch terminal rows; the standalone path checks it before calling).
func (c *Core) writeDecisionTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow,
	t *store.TaskRow, decision *model.ReviewDecision, now time.Time) (int64, error) {
	// The no-churn law: identical substance (class + reviewer +
	// reason + rule) writes nothing. The timestamps and the setter are
	// the moment's metadata, not the decision.
	if decision != nil {
		var current model.ReviewDecision
		if t.ReviewDecisionJSON != nil && json.Unmarshal([]byte(*t.ReviewDecisionJSON), &current) == nil {
			if current.Class == decision.Class && current.Reviewer == decision.Reviewer &&
				current.Reason == decision.Reason && current.Rule == decision.Rule {
				return 0, nil
			}
		}
	} else if t.ReviewDecisionJSON == nil {
		return 0, nil
	}
	var jsonText *string
	if decision != nil {
		raw, err := json.Marshal(decision)
		if err != nil {
			return 0, model.Internalf("review-decision: marshal: %v", err)
		}
		s := string(raw)
		jsonText = &s
	} else {
		// The clear: a pointer to "" (the store contract: nil =
		// leave as is, "" = back to no decision recorded).
		empty := ""
		jsonText = &empty
	}
	if err := store.SetReviewDecision(ctx, tx, t.ID, jsonText, decisionBy(decision), now); err != nil {
		return 0, model.Internalf("write review decision: %v", err)
	}
	data := map[string]any{}
	if decision != nil {
		data = map[string]any{
			"class":      decision.Class,
			"reviewer":   decision.Reviewer,
			"reason":     decision.Reason,
			"rule":       decision.Rule,
			"decided_by": decision.DecidedBy,
		}
	} else {
		data["cleared"] = true
	}
	return c.appendEventTx(ctx, tx, b, t.ID, string(model.EventReviewDecision), decisionBy(decision), data, now)
}

// decisionBy is the event's actor: the decision's setter, or "board"
// for a clear (the board's own retraction — the routing that no
// longer fires, the reflex that releases).
func decisionBy(d *model.ReviewDecision) string {
	if d != nil && d.DecidedBy != "" {
		return d.DecidedBy
	}
	return boardActor
}

// quote is the small quoting helper for refusal messages (a value with
// spaces or quotes must not read as sentence structure).
func quote(s string) string {
	if s == "" {
		return "empty"
	}
	return `"` + s + `"`
}
