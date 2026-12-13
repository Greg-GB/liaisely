// SPDX-License-Identifier: AGPL-3.0-only

// reflex.go — the board's own moves (actor "board").
//
// Reflexes run inside the same transaction as the terminal move that
// triggers them, so state, activity log, and reflex effects commit or roll
// back together (P2: state and log can never disagree).
//
// Two reflexes (plan §5, W3, P1):
//
//  1. dependency release — when a blocker ends, every dependent that sits in
//     the start role and whose blockers are ALL terminal moves to the ready
//     role (the W1 "dependency release" edge). Dependents parked elsewhere
//     (blocked, active…) are left alone: releasing them is their owner's
//     call, not the board's.
//
//  2. rollup — when a task's children are all terminal, the parent completes
//     itself (note "all children done") — unless the parent is active (its
//     owner finishes the move) or is review-gated with a reviewer (only the
//     reviewer may end a gated task). In those cases a rollup-ready event is
//     emitted instead, so the working agent / reviewer sees the trigger in
//     the activity stream.
package logic

import (
	"context"
	"database/sql"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// boardActor is the actor name for all reflex moves and events. The board
// is an identity on the roster just like an agent (it shows up in
// activity and in who as the referee).
const boardActor = "board"

// reflexesTx runs every reflex triggered by t reaching a terminal status.
// Returns the seqs of the events it wrote (published to the long-poll bus
// by the caller after commit).
func (c *Core) reflexesTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, wf *model.Workflow, t *store.TaskRow, now time.Time) ([]int64, error) {
	var seqs []int64
	s, err := c.releaseDependentsTx(ctx, tx, b, wf, t, now)
	if err != nil {
		return nil, err
	}
	seqs = append(seqs, s...)
	s, err = c.rollupParentTx(ctx, tx, b, wf, t, now)
	if err != nil {
		return nil, err
	}
	seqs = append(seqs, s...)
	return seqs, nil
}

// releaseDependentsTx moves every ready-to-go dependent of finished task t
// from the start role to the ready role.
func (c *Core) releaseDependentsTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, wf *model.Workflow, t *store.TaskRow, now time.Time) ([]int64, error) {
	startSt, ok := wf.ByRole(model.RoleStart)
	if !ok {
		return nil, model.Internalf("workflow has no start role")
	}
	readySt, ok := wf.ByRole(model.RoleReady)
	if !ok {
		return nil, model.Internalf("workflow has no ready role")
	}
	deps, err := store.DependentsOf(ctx, tx, b.Key, t.Key)
	if err != nil {
		return nil, model.Internalf("load dependents of %s: %v", t.Key, err)
	}
	var seqs []int64
	for _, d := range deps {
		// Only start-role dependents auto-release (plan: the W1 edge is
		// backlog → ready). Anything else stays where it is.
		if d.Status != startSt.Key {
			continue
		}
		// The trigger only counts when ALL blockers are now terminal.
		if err := c.blockersSatisfied(ctx, tx, d, wf); err != nil {
			continue
		}
		// All blockers are terminal: the blocked_by list now points only at
		// done/cancelled rows — a blockage that no longer exists. Clear it as
		// part of the release (LIA-738): a ready row carries no live blockage,
		// and the history lives in the event log (the field is the current
		// state, the events are the record). A subsequent block starts from a
		// clean field.
		if err := store.SetBlockers(ctx, tx, d.ID, nil); err != nil {
			return nil, model.Internalf("clear blockers of %s: %v", d.Key, err)
		}
		d.BlockedBy = nil
		pm := &plannedMove{
			patch: store.StatusPatch{Status: readySt.Key, Actor: boardActor, Now: now},
			kind:  model.EventTaskMoved,
			data: map[string]any{
				"from":   startSt.Key,
				"to":     readySt.Key,
				"reflex": boardActor,
			},
		}
		seq, err := c.applyMoveTx(ctx, tx, b, d, pm, now)
		if err != nil {
			return nil, err
		}
		if seq > 0 {
			seqs = append(seqs, seq)
		}
	}
	return seqs, nil
}

// rollupParentTx completes t's parent when all of the parent's children are
// terminal, or emits a rollup-ready event when the parent cannot end itself.
func (c *Core) rollupParentTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, wf *model.Workflow, t *store.TaskRow, now time.Time) ([]int64, error) {
	if t.ParentID == nil {
		return nil, nil
	}
	parent, err := store.GetTaskByID(ctx, tx, *t.ParentID)
	if err != nil {
		return nil, model.Internalf("load parent of %s: %v", t.Key, err)
	}
	if parent == nil || parent.Board != b.Key {
		return nil, nil // orphaned pointer; creation prevents this
	}
	children, err := store.ChildrenOf(ctx, tx, parent.ID)
	if err != nil {
		return nil, model.Internalf("load children of %s: %v", parent.Key, err)
	}
	allTerminal := len(children) > 0
	for _, ch := range children {
		st, ok := wf.Status(ch.Status)
		if !ok || st.Role != model.RoleEnd {
			allTerminal = false
			break
		}
	}
	if !allTerminal {
		return nil, nil
	}

	// Rollup-ready instead of a move: the parent has a live owner or a
	// reviewer whose approval the end requires.
	//
	// Pre-end gate (M12, LIA-142, docs/engine-law.md §7): the
	// end status's gate is a third reason — the board does not run
	// gates; the reflex emits rollup-ready with the "gated" reason and
	// the parent's owner ends it through the gated move path.
	endSt, err := wf.PrimaryEnd()
	if err != nil {
		return nil, model.Internalf("parent %s: %v", parent.Key, err)
	}
	pSt, ok := wf.Status(parent.Status)
	if !ok {
		return nil, model.Internalf("parent %s in unknown status %s", parent.Key, parent.Status)
	}
	gated := wf.Review.GatedBy == "reviewer" && parent.Reviewer != ""
	reason := ""
	switch {
	case endSt.Gate != nil:
		reason = "gated"
	case pSt.Role == model.RoleActive:
		reason = "parent-active"
	case gated:
		reason = "review-gated"
	}
	if reason != "" {
		seq, err := c.appendEventTx(ctx, tx, b, parent.ID, string(model.EventRollupReady), boardActor,
			map[string]any{"reason": reason, "child": t.Key}, now)
		if err != nil {
			return nil, err
		}
		if c.obs != nil {
			c.obs.OnEvent(string(model.EventRollupReady))
		}
		return []int64{seq}, nil
	}

	// Parent ends itself: the note is the rollup evidence.
	empty := ""
	pm := &plannedMove{
		patch: store.StatusPatch{
			Status:        endSt.Key,
			Actor:         boardActor,
			Now:           now,
			BlockedStatus: &empty,
			BlockedReason: &empty,
		},
		kind: model.EventTaskMoved,
		data: map[string]any{
			"from":   parent.Status,
			"to":     endSt.Key,
			"note":   "all children done",
			"reflex": boardActor,
		},
	}
	seq, err := c.applyMoveTx(ctx, tx, b, parent, pm, now)
	if err != nil {
		return nil, err
	}
	return []int64{seq}, nil
}
