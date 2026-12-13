// SPDX-License-Identifier: AGPL-3.0-only

// handover.go — the handover operation (docs/engine-features.md, LIA-38;
// the blocked-role extension is M9 D1, LIA-47).
//
//	handover transfers a held task from one agent to a named successor,
//	atomically: the successor's claim starts at the handover (fresh TTL),
//	the outgoing claim ends at that instant, status and reviewer are
//	untouched, and one task-handover event is the audit record (who
//	decided, to whom, what the note says, which WIP branch). It is a
//	decision, not a suggestion: the outgoing agent can get the task back
//	only by the ordinary laws (the successor's TTL lapse, or the
//	successor handing over again).
//
// Held means the active role (a live claim) or the blocked role (M9 D1:
// the vanished-assignee path — a dead agent's blocked queue was
// unreachable by any engine op, the M8 incident that forced a one-off
// owner DB edit). A blocked task may legally have no assignee (blocked
// from ready, never claimed); handing it over gives it one.
//
// The abandon variant is the same operation with an empty branch: the
// outgoing agent is down and its WIP unrecoverable; the note marks the
// boundary between the lost work and the new work.
package logic

import (
	"context"
	"database/sql"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// Handover transfers a held task to a named successor (design §2, §8):
//
//   - the task must be held: the active role (a live claim) or the
//     blocked role (M9 D1: the vanished-assignee takeover) — handover of
//     a ready task is meaningless (claim it), of a terminal or review
//     task it is refused;
//   - the initiator is stamped on the event and may not be the current
//     assignee (self-handover is a loophole the release law already
//     closes);
//   - the note is required (the handover record: what is done, what is
//     open, what the successor should do first);
//   - the successor must be a named agent on the roster; it does not
//     have to be alive (the task is theirs when they wake).
//
// Effect (atomic, one write transaction): assignee := to;
// claim_expires_at := now + claim TTL; status and reviewer unchanged;
// version bumped; exactly one task-handover event (actor = initiator,
// data: from, to, note, branch?).
func (c *Core) Handover(ctx context.Context, board, key, to, note string, branch *string, actor string) (*model.Task, error) {
	// The note bound (M13, LIA-318, per-board LIA-339): handover has
	// its own transaction path, so the entry is capped here.
	capBytes, err := c.inputCapBytes(ctx, board)
	if err != nil {
		return nil, err
	}
	if err := checkInputLen("note", note, capBytes); err != nil {
		return nil, err
	}
	var (
		out  *model.Task
		seqs []int64
	)
	err = store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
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
		t, err := store.GetTaskByBoardKey(ctx, tx, board, key)
		if err != nil {
			return model.Internalf("load task: %v", err)
		}
		if t == nil {
			return taskNotFound(board, key)
		}
		fromSt, ok := wf.Status(t.Status)
		if !ok {
			return model.Internalf("task %s is in a status (%s) its workflow no longer defines", t.Key, t.Status)
		}
		// Law 1: the task must be held — the active role (a live claim)
		// or the blocked role (M9 D1: the vanished-assignee path; a dead
		// agent's blocked queue was unreachable by any engine op, the
		// M8 incident that forced a one-off owner DB edit). Ready: claim
		// it; terminal: final; review: the reviewer's approve/reject is
		// that path.
		switch fromSt.Role {
		case model.RoleActive, model.RoleBlocked:
		default:
			return model.Keyf(model.CodeForbiddenTransition,
				"task "+key+" is in "+t.Status+"; handover applies to held tasks (active or blocked role) only", key)
		}
		// An active task without an assignee is a corrupt row; a blocked
		// task may legally have none (blocked from ready, never claimed)
		// — handing it over gives it one.
		if fromSt.Role == model.RoleActive && t.Assignee == "" {
			return model.Internalf("task %s is in the active role but has no assignee", t.Key)
		}
		// Law 2: the initiator is stamped and may not be the assignee.
		if actor == t.Assignee {
			return model.Keyf(model.CodeForbidden,
				"initiator "+actor+" is the current assignee; self-handover is refused", key)
		}
		// Law 3: the note is required (note-gated, like done/approve).
		if note == "" {
			return model.Keyf(model.CodeNoteRequired,
				"handover requires a note (what is done, what is open, what to do first)", key)
		}
		// The cost report (LIA-445): the handover note is the second
		// report surface (with done) — the pinned `cost:` field, the
		// row's cost SO FAR (the successor reports the running total
		// at done — the cumulative law).
		var costPtr *float64
		if cost, reported := parseCostNote(note); reported {
			costPtr = &cost
		}
		// The successor: a named agent (does not have to be alive).
		// GetAgent returns (nil, nil) for a name never registered.
		ag, err := store.GetAgent(ctx, tx, to)
		if err != nil {
			return model.Internalf("look up successor: %v", err)
		}
		if ag == nil {
			return model.Keyf(model.CodeNotFound, "successor "+to+" is not a named agent", key)
		}
		// Effect: the successor's claim starts now; the outgoing claim
		// ends at this instant. Status unchanged (still the active or
		// blocked status); reviewer untouched. On a blocked row the fresh
		// TTL is inert until unblock (the reaper touches the active role
		// only; unblocking re-arms the claim with its own fresh TTL).
		ttl := claimTTL(wf, now)
		if err := store.UpdateStatus(ctx, tx, t.ID, store.StatusPatch{
			Status: t.Status, Assignee: &to, ClaimExpiresAt: &ttl,
			Cost: costPtr, Actor: actor, Now: now,
		}); err != nil {
			return model.Internalf("apply handover %s: %v", key, err)
		}
		data := map[string]any{"from": t.Assignee, "to": to, "note": note}
		if branch != nil && *branch != "" {
			data["branch"] = *branch
		}
		seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventTaskHandover), actor, data, now)
		if err != nil {
			return err
		}
		seqs = append(seqs, seq)
		if c.obs != nil {
			c.obs.OnEvent(string(model.EventTaskHandover))
		}
		fresh, err := store.GetTaskByBoardKey(ctx, tx, board, key)
		if err != nil || fresh == nil {
			return model.Internalf("reload task after handover: %v", err)
		}
		out, err = c.taskToModel(ctx, tx, fresh)
		return err
	})
	if err != nil {
		c.rejectEvent(ctx, board, key, actor, "handover -> "+to, err)
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	return out, nil
}
