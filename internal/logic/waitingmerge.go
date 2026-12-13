// SPDX-License-Identifier: AGPL-3.0-only

// waitingmerge.go — the awaiting-merge law (M12, LIA-218,
// docs/llm-surfaces.md §5): the shared definition of "the row is
// parked on the owner's merge", and the sync that marks it.
//
// A row is awaiting-merge when it sits in the active status (in_progress
// on the shipped workflows) and carries an open-PR artifact: a kind "pr"
// artifact whose poller fact observes the open state. The join is exact —
// the fact names the task and the PR ref, so a row with several PR
// artifacts waits when any of them is open, and a row whose artifact was
// patched off after the last observation does not (the fact is stale
// state, not a current deliverable).
//
// While a row is awaiting-merge, its claim is EXEMPT from the claim TTL:
// the reaper skips it, and the row's representation shows
// claim_expires_at null plus the awaiting_merge_since mark. The stored
// expiry is never nulled, so when the exemption ends (the fact goes
// terminal, or the row leaves the active role) the normal TTL applies
// from the original value: a row whose PR just merged after the TTL ran
// out lapses on the next sweep, one whose merge comes before expiry
// keeps its remaining TTL.
//
// The sync is LAZY, at the reap points only: it runs at the start of
// every reap pass (reapClaimsTx — every board write transaction on the
// board, plus the 60 s server-mode tick). The fact-report path does NOT
// run it: the LIA-60 law is that a report never mutates the task (no
// version bump, no row change), and LIA-218's scope is the claim-expiry
// path, not the fact surface. The lag is bounded: in server mode the
// mark follows the fact within the 60 s tick, and the safety property
// does not depend on the lag, because the sync runs in the SAME pass as
// the reap's skip check — a row whose fact observes open is never
// reaped, even when its stored expiry already passed.
//
// Consumers: the reaper's sync + skip (reapClaimsTx in claim.go). The
// stats' waiting_on_merge member (LIA-220) is the same predicate —
// whichever of the two PRs lands on main first is canonical; the other
// converges on rebase.

package logic

import (
	"context"
	"database/sql"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// awaitingMerge reports whether t is parked on the owner's merge: an
// active-status row whose kind "pr" artifact's poller fact observes the
// open state. facts is the board's pr-fact rows (store.ListPRFactsForBoard);
// an empty slice means no PR is observed open anywhere on the board, so
// no row waits.
func awaitingMerge(role model.Role, t *store.TaskRow, facts []*store.PRFactRow) bool {
	if role != model.RoleActive {
		return false
	}
	for _, a := range t.Artifacts {
		if a.Kind != "pr" {
			continue
		}
		for _, f := range facts {
			if f.TaskKey == t.Key && f.PRRef == a.Ref && f.State == model.PRStateOpen {
				return true
			}
		}
	}
	return false
}

// syncAwaitingMergeTx syncs the board's awaiting-merge marks against its
// current PR facts inside the caller's write transaction: it decides
// which rows' claims are EXEMPT from the claim TTL.
//
// It is bidirectional:
//   - a waiting row without the mark gets it (event claim-exempted);
//   - a marked row that no longer waits (the fact went terminal, the
//     artifact was patched off) loses it (event claim-exemption-ended) —
//     the normal TTL applies again from the STORED expiry, so a claim that
//     already ran out while exempt lapses on the next sweep.
//
// It is the universal lazy point: the reap pass (reapClaimsTx) runs it
// at its start — every board write transaction on the board, plus the
// 60 s server-mode tick. The fact-report path deliberately does NOT run
// it (a report never mutates the task — the LIA-60 law): the mark
// follows the fact at the next reap point, which in server mode is
// within the 60 s tick. It is idempotent: a mark already in its right
// state costs a scan and nothing more.
func (c *Core) syncAwaitingMergeTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, wf *model.Workflow, now time.Time, seqs *[]int64) error {
	rows, err := store.ActiveClaimedRows(ctx, tx, b.Key, wf.Claim.To)
	if err != nil {
		return model.Internalf("active rows: %v", err)
	}
	if len(rows) == 0 {
		return nil
	}
	facts, err := store.ListPRFactsForBoard(ctx, tx, b.Key)
	if err != nil {
		return model.Internalf("board pr facts: %v", err)
	}
	for _, t := range rows {
		waiting := awaitingMerge(model.RoleActive, t, facts)
		switch {
		case waiting && t.AwaitingMergeSince == nil:
			since := now
			if err := store.SetAwaitingMerge(ctx, tx, t.ID, &since, now); err != nil {
				return err
			}
			seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventClaimExempted), boardActor,
				map[string]any{"task": t.Key, "assignee": t.Assignee}, now)
			if err != nil {
				return err
			}
			*seqs = append(*seqs, seq)
			if c.obs != nil {
				c.obs.OnEvent(string(model.EventClaimExempted))
			}
		case !waiting && t.AwaitingMergeSince != nil:
			zero := time.Time{}
			if err := store.SetAwaitingMerge(ctx, tx, t.ID, &zero, now); err != nil {
				return err
			}
			seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventClaimExemptionEnded), boardActor,
				map[string]any{"task": t.Key, "assignee": t.Assignee}, now)
			if err != nil {
				return err
			}
			*seqs = append(*seqs, seq)
			if c.obs != nil {
				c.obs.OnEvent(string(model.EventClaimExemptionEnded))
			}
		}
	}
	return nil
}
