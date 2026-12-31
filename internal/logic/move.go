// SPDX-License-Identifier: AGPL-3.0-only

// move.go — the transition law. Every status change on the board flows
// through planMove (validation) + applyMoveTx (mutation + event + reflexes)
// inside one BEGIN IMMEDIATE transaction. This file encodes the rules from
// the plan's §5 workflow semantics; the comments there read as the spec.
//
// The law, in one pass:
//
//   - terminal is final: nothing leaves an end-role status
//   - start is an entry: tasks cannot be moved back to it
//   - ready: entered from start (all blockers terminal), by unblocking, or
//     by the assignee's release of a held (active-role) task
//   - active: entered from ready (claim), refreshed in place (heartbeat),
//     or from review by the reviewer's rejection
//   - review: entered from active only
//   - end: note when the status requires one; review-gated tasks with a
//     reviewer cannot be ended from active (review → approve first); only
//     the reviewer's approval completes out of review (cancellation stays
//     open from any non-terminal status)
//   - blocked: entered from ready/active/review with a reason; the
//     pre-block status is stored
//   - unblock: returns EXACTLY to the stored status (or to a terminal
//     status, e.g. cancelled, per "cancelled from any non-terminal")
//   - assignee invariant: only the assignee may move a claimed task; reflexes,
//     the reviewer's approve/reject, and the board are exempt by design
package logic

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// moveOpts flags the flavour of a transition, each relaxing exactly one
// rule (and only that rule):
//
//	isReflex   — the board is moving a task on its own (dependency release,
//	             rollup). Bypasses the assignee invariant; the board IS law.
//	viaApprove — the reviewer's approval: the only legal review→end path.
//	viaReject  — the reviewer's rejection: the only legal review→active
//	             path; the assignee's claim is restored with a fresh TTL.
//	isRelease  — the assignee's voluntary release of a held task: the only
//	             legal active→ready path; assignee and claim TTL are
//	             cleared, the row is re-armed for any agent.
type moveOpts struct {
	isReflex   bool
	viaApprove bool
	viaReject  bool
	isRelease  bool
}

// plannedMove is the outcome of validating a transition: the store patch to
// apply, the event to record, and the payload for that event.
type plannedMove struct {
	patch     store.StatusPatch
	kind      model.EventKind
	data      map[string]any
	heartbeat bool // same-status refresh: bumps TTL, records NO event
	// toReview — the target is the review role: the named reviewer is
	// the actor of the pending decision (the reviewer wake, LIA-697).
	toReview bool
	// reflexSeq — the review-routing reflex's task-patched event seq
	// (LIA-441): 0 when the reflex did not fire. The caller publishes
	// it with its own seqs (the event is durable in the tx either way).
	reflexSeq int64
}

// claimTTL computes the expiry for a new or refreshed claim.
func claimTTL(wf *model.Workflow, now time.Time) time.Time {
	return now.Add(time.Duration(wf.Claim.TTLMin) * time.Minute)
}

// claimMaxHeld resolves the per-agent cap on active tasks (LIA-46): an
// absent/0 max_held means the engine default of one — the one-at-a-time
// claim law.
func claimMaxHeld(wf *model.Workflow) int {
	if wf.Claim.MaxHeld < 1 {
		return 1
	}
	return wf.Claim.MaxHeld
}

// endGateRefusal — the end-role evidence gates at the move's single choke
// point (M13, LIA-341): requires_note (the note half) and
// requires_artifact (the hard-evidence half: the row must carry at least
// one artifact row). Every path into the end role is refused
// identically — the done verb, the reviewer's approve, a blocked row's
// terminal exit, and the operator's forced move. Absent flags = today,
// byte-for-byte.
func endGateRefusal(toSt model.Status, t *store.TaskRow, note string) (code, msg string, refused bool) {
	if toSt.RequiresNote && note == "" {
		return model.CodeNoteRequired, "moving to " + toSt.Key + " requires an evidence note", true
	}
	if toSt.RequiresArtifact && len(t.Artifacts) == 0 {
		return model.CodeArtifactRequired,
			"moving to " + toSt.Key + " requires an artifact (the row carries none; set one with task patch " + t.Key + " --artifacts)", true
	}
	return "", "", false
}

// endKeys returns the workflow's end-role status keys — the CLOSED set
// for the container law (M13, LIA-342): a child in an end role (done or
// cancelled on the shipped workflows) counts as closed.
func endKeys(wf *model.Workflow) []string {
	var keys []string
	for _, s := range wf.Statuses {
		if s.Role == model.RoleEnd {
			keys = append(keys, s.Key)
		}
	}
	return keys
}

// containerGate — the container law (M13, LIA-342): a task that HAS
// children (any row whose parent points at it) cannot reach an end role
// while any child is not itself in an end role — the container is not
// complete until its children are (a cancelled child counts as closed).
// The refusal is the named key CHILDREN_OPEN (409 class, not retryable —
// closing a child is the fix, not a retry), at the same choke point as
// the note gate: the operator's forced move, a blocked row's terminal exit,
// and every workflow move into the end role (the done verb, the
// reviewer's approve, any workflow move). A task with no children is
// byte-for-byte today.
func (c *Core) containerGate(ctx context.Context, tx *sql.Tx, t *store.TaskRow, wf *model.Workflow) *model.Error {
	total, closed, err := store.CountChildren(ctx, tx, t.Board, t.ID, endKeys(wf))
	if err != nil {
		return model.Internalf("count children: %v", err)
	}
	if open := total - closed; open > 0 {
		return model.Keyf(model.CodeChildrenOpen,
			"the task is a container with "+strconv.Itoa(open)+" open child task(s): it cannot reach the end role until every child is in an end role (done or cancelled)", t.Key)
	}
	return nil
}

// prematureDoneGate — the premature-done law (M13, LIA-582, tightened by
// LIA-1211): the engine-side twin of the convention "the done note
// follows the merged wake, never the PR opening." A move to the primary
// end (done) is refused while the row carries a kind="pr" artifact whose
// observed PR fact is open, closed without a merge, or MISSING entirely —
// the refusal names the PR ref. This is the machine-visible half of the
// 2026-11-26 incident (the LIA-576 shape: artifact recorded, PR still
// open); the no-artifact half (LIA-572) stays convention-only — a mark
// cannot be computed from data the board does not have.
//
// The arms, as LIA-1211 set them (2026-12-19):
//
//   - a ref with a MERGED fact passes — the merge is observed;
//   - a ref observed open or closed without a merge is refused — the
//     merge is not observed (the 2026-11-26 shape);
//   - a ref with NO observed fact is refused too — an unobserved PR is
//     not an observed merge. The earlier unobserved arm (LIA-476: the
//     merged wake arrived 68 minutes after the merge in the 2026-11-23
//     incident) let every merely-unpolled PR through, and the 2026-12-19
//     instance set (LIA-1182/1185/1192/1203/1204 — each done'd while its
//     PR was still open, the poller's open fact arriving AFTER the done)
//     went through exactly that arm. The liveness LIA-476 protects has a
//     named worker-side surface: task_pr_report. The assignee who
//     verified the merge directly on GitHub reports it (the same report
//     the merged-wake loop files) and the ref passes — observation is
//     the agent's own act, not a wait on the poller.
//
// The choke point is the NON-forced end entry: the done verb, the
// reviewer's approve, and a blocked row's terminal exit. The operator's
// forced move stands over the gate by law — it is the escape, and the
// isOperator branch of planMove never calls this gate. Cancel (the other
// end role) is not the primary end and never rides this gate.
func (c *Core) prematureDoneGate(ctx context.Context, tx *sql.Tx, t *store.TaskRow, wf *model.Workflow, toSt model.Status) *model.Error {
	primary, err := wf.PrimaryEnd()
	if err != nil {
		return model.Internalf("primary end: %v", err)
	}
	if toSt.Key != primary.Key {
		return nil // the law is about the primary end (done)
	}
	var prRefs []string
	for _, a := range t.Artifacts {
		if a.Kind == model.ArtifactKindPr {
			prRefs = append(prRefs, a.Ref)
		}
	}
	if len(prRefs) == 0 {
		return nil // no PR identity: nothing to have merged
	}
	facts, err := store.ListPRFacts(ctx, tx, t.Board, t.Key)
	if err != nil {
		return model.Internalf("list pr facts: %v", err)
	}
	for _, ref := range prRefs {
		merged, blocked, blockedState := false, false, ""
		for _, fc := range facts {
			if fc.PRRef != ref {
				continue
			}
			switch fc.State {
			case model.PRStateMerged:
				merged = true
			case model.PRStateOpen, model.PRStateClosed:
				blocked, blockedState = true, fc.State
			}
		}
		if merged {
			continue // the merge is observed: the ref passes
		}
		if blocked {
			return model.Keyf(model.CodePRNotMerged,
				"the task's PR "+ref+" is observed "+blockedState+" (not merged): it cannot reach "+primary.Key+" until the merge is observed (wait for the merged wake; the operator's forced move stands over the gate)", t.Key)
		}
		// No observed fact for this ref (LIA-1211): an unobserved PR is not
		// an observed merge. The worker-side surface is task_pr_report — the
		// assignee who verified the merge on GitHub reports it (the same
		// report the merged-wake loop files) and the ref passes; the
		// operator's forced move stands over the gate.
		return model.Keyf(model.CodePRNotMerged,
			"the task's PR "+ref+" has no observed merge fact: it cannot reach "+primary.Key+" until the merge is observed (verify on GitHub and report it with task_pr_report, or wait for the merged wake; the operator's forced move stands over the gate)", t.Key)
	}
	return nil
}

// supersededReviewEnd — the superseded-review end law (M13, LIA-559;
// extended to the primary end in LIA-711). A review-gated row whose merge
// out-ran the review is a RECORD, not a gate: the assignee may move it to
// EITHER end (done or cancel) with a note recording the override, without
// the reviewer's approval — from the active role and from the review role
// (a merged row parked in review is a record too; the anti-trap law already
// let it cancel, and done gets the same exit). On a review-gated board a
// merged PR is itself a record of judgment: such a row can only land
// through the named reviewer acting or the owner, so the gate's purpose
// (a verdict before the work lands) is already met. The exemption holds
// when ALL of:
//
//   - the row carries at least one kind="pr" artifact AND the engine
//     has observed a MERGED fact for EVERY one of them — any of the
//     row's PRs still open (or closed, or unobserved) keeps the gate:
//     the review still has something to judge;
//   - a note is given, even for workflows whose end status does not
//     require one (W2's cancelled does not; done requires one
//     anyway): the note is the durable record of the override (the
//     merge commit the row records), so an empty note is refused
//     NOTE_REQUIRED.
//
// The call sites are actor-scoped: from the active role only the
// assignee may move a claimed row (the work-loss law above); from the
// review role the same assignee invariant applies (the reviewer's own
// approve/reject are the normal completion paths — the exemption is the
// record exit, not a bypass of the reviewer's judgment for unmerged
// work). The operator bypasses the review gate as it always has. Every
// shape outside the exemption returns the gate refusal unchanged —
// byte for byte.
func (c *Core) supersededReviewEnd(ctx context.Context, tx *sql.Tx, t *store.TaskRow, wf *model.Workflow, toSt model.Status, note string) (code, msg string, exempt bool, err error) {
	var prRefs []string
	for _, a := range t.Artifacts {
		if a.Kind == model.ArtifactKindPr {
			prRefs = append(prRefs, a.Ref)
		}
	}
	if len(prRefs) == 0 {
		return "", "", false, nil // no PR identity: nothing to have merged
	}
	facts, err := store.ListPRFacts(ctx, tx, t.Board, t.Key)
	if err != nil {
		return "", "", false, err
	}
	for _, ref := range prRefs {
		merged := false
		for _, fc := range facts {
			if fc.PRRef == ref && fc.State == model.PRStateMerged {
				merged = true
				break
			}
		}
		if !merged {
			return "", "", false, nil // a PR on the row is not merged: the gate stands
		}
	}
	if note == "" {
		return model.CodeNoteRequired,
			"the superseded-review end (the row's PRs merged before the review produced a verdict) requires a note recording the override", false, nil
	}
	return "", "", true, nil
}

// planMove validates a transition and returns the mutation to apply.
// It does NOT touch the database except for blocker reads and the
// review-routing reflex (LIA-441): when the row enters the review role
// with an empty reviewer and a qualified idle reviewer exists, the
// reflex names it in the same transaction (the board actor).
func (c *Core) planMove(ctx context.Context, tx *sql.Tx, t *store.TaskRow, wf *model.Workflow, toKey, note, actor string, now time.Time, opts moveOpts) (*plannedMove, error) {
	fromSt, ok := wf.Status(t.Status)
	if !ok {
		return nil, model.Internalf("task %s is in a status (%s) its workflow no longer defines", t.Key, t.Status)
	}
	toSt, ok := wf.Status(toKey)
	if !ok {
		return nil, model.BadRequest("unknown status " + toKey)
	}
	f := func(code, msg string) (*plannedMove, error) {
		return nil, model.Keyf(code, msg, t.Key)
	}

	// Terminal is final: nothing leaves an end role.
	if fromSt.Role == model.RoleEnd {
		return f(model.CodeForbiddenTransition, "task is terminal ("+fromSt.Key+")")
	}

	// The actor's principal class (LIA-282): an operator (the human
	// authority token) is exempt from the actor-scoped laws below and
	// moves by the forced-transition law instead of the workflow graph.
	isOperator := c.isOperatorActor(ctx, tx, actor)

	// Assignee invariant (work-loss protocol): only the assignee may move a
	// claimed task. Reflexes and the reviewer's approve/reject are exempt by
	// design — they are the board's and the reviewer's own moves. The
	// operator is exempt too (LIA-282): its whole point is to move any
	// row, regardless of the assignee.
	if !isOperator && !opts.isReflex && !opts.viaApprove && !opts.viaReject && t.Assignee != "" && actor != t.Assignee {
		return f(model.CodeNotAssignee, "only the assignee ("+t.Assignee+") may move this task")
	}

	ttl := claimTTL(wf, now)
	pm := &plannedMove{
		patch:    store.StatusPatch{Status: toSt.Key, Actor: actor, Now: now},
		toReview: toSt.Role == model.RoleReview,
	}
	unblocking := false
	releasing := false

	if isOperator {
		// Forced transition (LIA-282): the workflow graph is skipped —
		// the operator moves any row to any status. Kept for the
		// operator, like for everyone: terminal is final (checked
		// above), start is an entry (nothing enters it), and the
		// evidence gates — a RequiresNote end status needs its evidence
		// note, a RequiresArtifact end status its artifact row (M13,
		// LIA-341), the blocked role its reason (the evidence record).
		if toSt.Role == model.RoleStart {
			return f(model.CodeForbiddenTransition, "tasks cannot be moved back to the start role")
		}
		if fromSt.Key == toSt.Key {
			// Same-status is the heartbeat case on the active role —
			// the assignee's act. The operator has no claim to
			// refresh (claiming is refused for it), so a no-move is a
			// refusal, not a refresh.
			return f(model.CodeForbiddenTransition,
				"the task is already in "+toSt.Key+" (a same-status move is a heartbeat — the assignee's act)")
		}
		if code, msg, refused := endGateRefusal(toSt, t, note); refused {
			return f(code, msg)
		}
		if toSt.Role == model.RoleEnd {
			// The container law (M13, LIA-342): the forced move into an
			// end role is the same choke point.
			if err := c.containerGate(ctx, tx, t, wf); err != nil {
				return nil, err
			}
		}
		if toSt.Role == model.RoleBlocked && note == "" {
			return f(model.CodeNoteRequired, "blocking requires a reason")
		}
		// Claim bookkeeping for the hold roles: the ready role is the
		// open pool (unassigned); the active role is HELD — a forced
		// entry keeps the row's existing assignee and re-arms the TTL
		// (the operator cannot create a claim: claiming is the
		// worker's act).
		switch toSt.Role {
		case model.RoleReady:
			empty := ""
			zero := time.Time{}
			pm.patch.Assignee = &empty
			pm.patch.ClaimExpiresAt = &zero
		case model.RoleActive:
			if t.Assignee == "" {
				return f(model.CodeForbiddenTransition,
					"the active role is held: this row has no assignee to hold it (claim it first, or move it to a non-hold status)")
			}
			a := t.Assignee
			pm.patch.Assignee = &a
			pm.patch.ClaimExpiresAt = &ttl
		case model.RoleBlocked:
			prev, reason := fromSt.Key, note
			pm.patch.BlockedStatus = &prev
			pm.patch.BlockedReason = &reason
		}
		if fromSt.Role == model.RoleBlocked {
			// Leaving the blocked role clears the block state (like
			// every other exit).
			empty := ""
			pm.patch.BlockedStatus = &empty
			pm.patch.BlockedReason = &empty
		}
		// The audit mark: the transition bypassed the workflow graph
		// (the event's actor column already carries the operator's
		// name).
		pm.data = map[string]any{"forced": true}
	} else {
		// Release law, first half: release applies to HELD (active-role) rows
		// only — refused here, before the role switch, because a row blocked
		// from ready stores "ready" as its pre-block status and the release
		// target IS that status: without this guard the blocked case below
		// would treat the release as its own unblock instead of refusing it.
		if opts.isRelease && fromSt.Role == model.RoleBlocked {
			return f(model.CodeForbiddenTransition, "task is blocked — unblock is its exit (release applies to held rows)")
		}

		switch {
		// Blocked source: the ONLY exits are the stored status (unblock) and
		// the terminal roles ("cancelled from any non-terminal").
		case fromSt.Role == model.RoleBlocked:
			stored := t.BlockedStatus // set at block time; nil only on corrupt rows
			isUnblock := stored != nil && *stored == toSt.Key
			if !isUnblock && toSt.Role != model.RoleEnd {
				return f(model.CodeForbiddenTransition, "blocked task must return to "+strPtr(stored)+" or a terminal status")
			}
			empty := ""
			pm.patch.BlockedStatus = &empty
			pm.patch.BlockedReason = &empty
			if isUnblock {
				unblocking = true
				switch toSt.Role {
				case model.RoleReady:
					// Back in the open pool: any agent may claim it.
					pm.patch.Assignee = &empty
					zero := time.Time{}
					pm.patch.ClaimExpiresAt = &zero
				case model.RoleActive:
					// Claim re-armed for the same assignee with a fresh TTL.
					if t.Assignee == "" {
						return nil, model.Internalf("task %s lost its assignee while blocked", t.Key)
					}
					a := t.Assignee
					pm.patch.Assignee = &a
					pm.patch.ClaimExpiresAt = &ttl
				}
			} else if code, msg, refused := endGateRefusal(toSt, t, note); refused {
				// blocked → a note- or artifact-requiring terminal
				// status (done).
				return f(code, msg)
			}
			if toSt.Role == model.RoleEnd {
				// The container law (M13, LIA-342): a blocked row's
				// terminal exit is the same choke point.
				if err := c.containerGate(ctx, tx, t, wf); err != nil {
					return nil, err
				}
				// The premature-done law (M13, LIA-582): the terminal
				// exit to the primary end rides the same gate as the
				// active-role case.
				if err := c.prematureDoneGate(ctx, tx, t, wf, toSt); err != nil {
					return nil, err
				}
			}

		case toSt.Role == model.RoleStart:
			return f(model.CodeForbiddenTransition, "tasks cannot be moved back to the start role")

		case toSt.Role == model.RoleReady:
			if opts.isRelease {
				// Release (M10, LIA-93): the assignee returns a held row to the
				// pool. Only the active role is HELD — a review row is not
				// (the reviewer's approve/reject and cancel are the review
				// exits), a blocked row exits via unblock, a ready row is
				// already in the pool, and an end row is final. The row is
				// re-armed for any agent (assignee + TTL cleared, mirroring
				// the unblock-to-ready path). No blocker check (that
				// precedent too): a released row with live blockers waits in
				// the pool, where the claim side refuses it until they land.
				if fromSt.Role != model.RoleActive || t.Assignee == "" {
					return f(model.CodeForbiddenTransition, "can only release a held (active) task")
				}
				empty := ""
				zero := time.Time{}
				pm.patch.Assignee = &empty
				pm.patch.ClaimExpiresAt = &zero
				releasing = true
				break
			}
			if fromSt.Role != model.RoleStart {
				return f(model.CodeForbiddenTransition, "can only enter ready from the start role or by unblocking")
			}
			if err := c.blockersSatisfied(ctx, tx, t, wf); err != nil {
				return nil, err
			}

		case toSt.Role == model.RoleActive:
			switch {
			case fromSt.Role == model.RoleReady:
				// Claim: atomic ready → active with a TTL (the loop primitive).
				if t.Assignee != "" {
					return f(model.CodeForbiddenTransition, "ready task is already assigned")
				}
				// Per-agent cap on held tasks (LIA-46). The claim primitive's
				// held-check runs before any move, so a plain claim never reaches
				// here while holding — the cap binds the raw move path (task move
				// / REST PATCH / task_move) and the keyed claim under cap pressure
				// (the keyed law: the refusal is the loud failure). Expired
				// claims were reaped before this plan, so "assignee + active
				// status" IS the held set — MINUS the merge-wait rows (the
				// the slot law: a row parked on the owner's merge is
				// board-owned and occupies no slot).
				capN := claimMaxHeld(wf)
				held, err := store.HeldClaimsOf(ctx, tx, t.Board, actor, wf.Claim.To)
				if err != nil {
					return nil, model.Internalf("count held tasks: %v", err)
				}
				if len(held) >= capN {
					return f(model.CodeForbiddenTransition,
						"agent already holds "+strconv.Itoa(len(held))+" active task(s) ("+strings.Join(held, ", ")+"); cap is max_held="+strconv.Itoa(capN)+" — finish or hand them over first")
				}
				a := actor
				pm.patch.Assignee = &a
				pm.patch.ClaimExpiresAt = &ttl
				pm.kind = model.EventClaimed
				pm.data = map[string]any{"ttl_min": wf.Claim.TTLMin}
			case fromSt.Key == toSt.Key:
				// Heartbeat: re-claiming your own active task refreshes the TTL.
				if t.Assignee == "" || actor != t.Assignee {
					return f(model.CodeNotAssignee, "only the assignee ("+t.Assignee+") may refresh this claim")
				}
				pm.patch.ClaimExpiresAt = &ttl
				pm.heartbeat = true
			case fromSt.Role == model.RoleReview && opts.viaReject:
				// Rejection: work resumes; the assignee keeps the task with a
				// fresh TTL (the review detour did not consume the claim).
				if t.Assignee == "" {
					return nil, model.Internalf("task %s has no assignee to reject back to", t.Key)
				}
				a := t.Assignee
				pm.patch.Assignee = &a
				pm.patch.ClaimExpiresAt = &ttl
				pm.kind = model.EventRejected
				pm.data = map[string]any{"assignee": a}
			default:
				return f(model.CodeForbiddenTransition, "cannot enter active "+toSt.Key+" from "+fromSt.Key)
			}

		case toSt.Role == model.RoleReview:
			// A ready row enters review only by the board's reflex (LIA-703,
			// the merged-PR advance): a ready row whose linked PR merged has
			// no work left to claim, so the board moves it to the gate
			// itself (the gate is preserved: the reviewer still approves).
			// The face path keeps the law byte for byte: a submit comes
			// from the active role.
			if fromSt.Role != model.RoleActive && !(opts.isReflex && fromSt.Role == model.RoleReady) {
				return f(model.CodeForbiddenTransition, "can only submit to review from the active role")
			}
			// Review entry law (LIA-111): review is a rendezvous with a
			// reviewer, not a dead end. Exits from review are
			// reviewer-only (approve/reject), so a row without a reviewer
			// could never be completed — entry without one is refused.
			// The law does not depend on gated_by. LIA-441 stands the
			// reflex in front of the refusal: the board first names a
			// qualified idle reviewer (the deterministic pick, written as
			// the board actor); the refusal stands only when no candidate
			// exists (today's behavior, byte for byte).
			if t.Reviewer == "" {
				b, _, err := c.boardAndWorkflow(ctx, tx, t.Board)
				if err != nil {
					return nil, err
				}
				pick, seq, err := c.applyReviewReflex(ctx, tx, b, t, wf, now)
				if err != nil {
					return nil, err
				}
				if pick == "" {
					return f(model.CodeForbiddenTransition,
						"cannot submit to review without a reviewer; set one first (task patch <key> -reviewer <agent>; must differ from the assignee) or keep the task in the active role")
				}
				t.Reviewer = pick // the row carries the truth for the laws below
				pm.reflexSeq = seq
			}
			// Review-entry self-guard (LIA-528): a row whose reviewer IS the
			// working agent cannot complete — the review exits are
			// reviewer-only and the self-approval law (task.go, LIA-7)
			// refuses the assignee's own approve, so entry would strand the
			// row in review with no non-operator exit. Refuse at entry with
			// the fix named. The reflex cannot rescue this shape (its
			// candidates structurally exclude the assignee); the patch law
			// keeps the shape from arising later (reviewer != assignee).
			if t.Assignee != "" && t.Reviewer == t.Assignee {
				return f(model.CodeForbiddenTransition,
					"cannot submit to review: the reviewer ("+t.Reviewer+") is the working agent — the review exits are reviewer-only and self-approval is refused, so the row would strand in review. Reassign the reviewer to a different reviewer-role agent (task patch <key> -reviewer <agent>) or use the operator surface")
			}

		case toSt.Role == model.RoleEnd:
			if code, msg, refused := endGateRefusal(toSt, t, note); refused {
				return f(code, msg)
			}
			// The container law (M13, LIA-342): the done verb, the
			// reviewer's approve, and every workflow move into the end role
			// ride this one case.
			if err := c.containerGate(ctx, tx, t, wf); err != nil {
				return nil, err
			}
			// The premature-done law (M13, LIA-582): the done verb and
			// the reviewer's approve ride this same case — a row whose
			// observed PR fact is open or closed (not merged) cannot reach
			// the primary end. The operator's forced move stands over the
			// gate (the isOperator branch never calls it).
			if err := c.prematureDoneGate(ctx, tx, t, wf, toSt); err != nil {
				return nil, err
			}
			if fromSt.Role == model.RoleActive && wf.Review.GatedBy == "reviewer" && t.Reviewer != "" {
				// The superseded-review end law (M13, LIA-559; LIA-711):
				// the merge out-ran the review, and the row is a record,
				// not a gate — the assignee ends it from here (done or
				// cancel) with a note recording the override. Every
				// other shape (open PR, closed PR, no fact) keeps the
				// gate, byte for byte.
				code, msg, exempt, err := c.supersededReviewEnd(ctx, tx, t, wf, toSt, note)
				if err != nil {
					return nil, err
				}
				if code != "" {
					return f(code, msg)
				}
				if !exempt {
					return f(model.CodeReviewGate, "task is review-gated (reviewer "+t.Reviewer+"): submit to the review role, then the reviewer approves")
				}
			}
			if fromSt.Role == model.RoleReview && !opts.viaApprove {
				// Only the reviewer's approval COMPLETES a task out of review.
				// The cancel end stays reachable from review: "cancelled from
				// any non-terminal status" (plan §5) — review must not become a
				// trap when the reviewer agent is dead or idle.
				primary, err := wf.PrimaryEnd()
				if err != nil {
					return nil, err
				}
				if toSt.Key == primary.Key {
					// The record exit (LIA-711): a row whose PRs all merged
					// is a record, not a gate — the assignee closes it out
					// of review with the note; the reviewer's approve
					// remains the normal completion path.
					code, msg, exempt, err := c.supersededReviewEnd(ctx, tx, t, wf, toSt, note)
					if err != nil {
						return nil, err
					}
					if code != "" {
						return f(code, msg)
					}
					if !exempt {
						return f(model.CodeForbiddenTransition,
							"only the reviewer's approval completes a task out of review")
					}
				}
			}

		case toSt.Role == model.RoleBlocked:
			if fromSt.Role != model.RoleReady && fromSt.Role != model.RoleActive && fromSt.Role != model.RoleReview {
				return f(model.CodeForbiddenTransition, "can only block from ready, active, or review")
			}
			if note == "" {
				return f(model.CodeNoteRequired, "blocking requires a reason")
			}
			prev, reason := fromSt.Key, note
			pm.patch.BlockedStatus = &prev
			pm.patch.BlockedReason = &reason
			// A claim blocked from active keeps its assignee and TTL; the
			// reaper does not touch blocked-role tasks (block is explicit).
		}
	}

	// Leaving the active role ends the awaiting-merge exemption (M12,
	// LIA-218): the mark is cleared atomically with the move. The reap
	// pass only ever sees active rows, so a mark on a row that has left
	// (review, ready via release, blocked, end) could never be cleared
	// by the sync — this rule is the only writer of the clear outside
	// it.
	if t.AwaitingMergeSince != nil && fromSt.Role == model.RoleActive && toSt.Role != model.RoleActive {
		zero := time.Time{}
		pm.patch.AwaitingMergeSince = &zero
	}

	// Leaving the active role also clears the last-gate-refusal mark
	// (M13, LIA-367): the mark belongs to the waiting row — the row is
	// no longer in the owner's merge queue, so the reason it waited is
	// no longer the row's state (the merge act has its own clear, in
	// RecordAutoMerge).
	if t.LastGateRefusal != nil && fromSt.Role == model.RoleActive && toSt.Role != model.RoleActive {
		empty := ""
		pm.patch.LastGateRefusal = &empty
	}

	// Common event payload (heartbeats record nothing).
	if !pm.heartbeat {
		pm.data = mergeData(pm.data, map[string]any{"from": fromSt.Key, "to": toSt.Key})
		if note != "" {
			pm.data["note"] = note
		}
		if unblocking {
			pm.data["unblock"] = true
		}
		if releasing {
			pm.data["release"] = true
		}
		if opts.isReflex {
			pm.data["reflex"] = boardActor
		}
		if pm.kind == "" {
			pm.kind = model.EventTaskMoved
		}
	}
	return pm, nil
}

// applyMoveTx applies a planned move: state patch, activity event, observer
// hooks. Returns the event seq (0 for heartbeats, which record no event).
func (c *Core) applyMoveTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, t *store.TaskRow, pm *plannedMove, now time.Time) (int64, error) {
	if err := store.UpdateStatus(ctx, tx, t.ID, pm.patch); err != nil {
		return 0, model.Internalf("apply move %s: %v", t.Key, err)
	}
	if pm.heartbeat {
		return 0, nil
	}
	seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(pm.kind), pm.patch.Actor, pm.data, now)
	if err != nil {
		return 0, err
	}
	// The done note (LIA-748, docs/engine-features.md): a move that lands
	// the task in the PRIMARY end status writes the task's note in this
	// same transaction — the note exists iff the move exists. This is
	// the single choke point every terminal path rides (the move, the
	// approve, the rollup reflex), so the provenance law holds for
	// every path by construction. A non-end target writes nothing
	// (doneNoteTx re-checks the primary end and no-ops).
	if !pm.heartbeat && pm.patch.Status != t.Status {
		if _, err := c.doneNoteTx(ctx, tx, b, t, pm, now); err != nil {
			return 0, err
		}
	}
	// The reviewer wake (LIA-697): a move INTO the review role names
	// the reviewer as the actor of the pending decision. The @-mention
	// is the board's wake protocol (the comment path) — a review
	// assignment is a mention: it must reach the reviewer's loop even
	// while they hold work. The move is the carrier (no comment:
	// comment_id 0); the row is already in the attention window via
	// its review-gate reason, the wake is what gets the loop to act.
	if pm.toReview && t.Reviewer != "" {
		if _, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventMentioned), pm.patch.Actor,
			map[string]any{"at": t.Reviewer, "comment_id": 0}, now); err != nil {
			return 0, err
		}
		if c.obs != nil {
			c.obs.OnMention(t.Reviewer)
		}
	}
	if c.obs != nil {
		c.obs.OnTransition(pm.patch.Actor, t.Status, pm.patch.Status)
		c.obs.OnEvent(string(pm.kind))
	}
	return seq, nil
}

// blockersSatisfied reports whether every blocker of t is in a terminal
// status. A missing blocker is treated as unsatisfied (fail closed).
func (c *Core) blockersSatisfied(ctx context.Context, tx *sql.Tx, t *store.TaskRow, wf *model.Workflow) error {
	blockers, err := store.BlockersOf(ctx, tx, t.ID)
	if err != nil {
		return model.Internalf("load blockers: %v", err)
	}
	for _, bk := range blockers {
		bt, err := store.GetTaskByBoardKey(ctx, tx, t.Board, bk)
		if err != nil {
			return model.Internalf("load blocker %s: %v", bk, err)
		}
		if bt == nil {
			return model.Keyf(model.CodeNotReady, "blocker "+bk+" does not exist", t.Key)
		}
		st, ok := wf.Status(bt.Status)
		if !ok || st.Role != model.RoleEnd {
			return model.Keyf(model.CodeNotReady, "blocked by "+bk+" (in "+bt.Status+")", t.Key)
		}
	}
	return nil
}

// MoveTask performs a validated status transition with optional optimistic
// concurrency (ifVersion). It is the single entry point for task_move,
// block, and unblock. done/approve/reject are thin wrappers that add their
// own rules on top of the same law.
func (c *Core) MoveTask(ctx context.Context, board, key, to, note string, ifVersion *int, actor string) (*model.Task, error) {
	return c.move(ctx, board, key, to, note, ifVersion, actor, moveOpts{})
}

// move is MoveTask with the transition flavour (moveOpts) exposed, so the
// wrapper laws (Release) plan through the SAME planMove/applyMoveTx path
// with exactly one rule relaxed.
func (c *Core) move(ctx context.Context, board, key, to, note string, ifVersion *int, actor string, opts moveOpts) (*model.Task, error) {
	// The note bound (M13, LIA-318) at the entry: it covers every
	// note-carrying move (move, done, unblock, release), and it runs
	// BEFORE the pre-end gate, which is handed the note.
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
	// Pre-end gate (M12, LIA-142, docs/engine-law.md §6): the
	// target status's gate, if any, runs BEFORE the write transaction —
	// the engine's transactions stay pure database work. A pass is
	// carried into the transaction and re-checked against the law it was
	// earned under (TOCTOU, §6). Any read the gate needs that fails (no
	// board, no task, no such status) skips the gate: the transaction's
	// own refusal is the answer — the engine never runs a brake it could
	// not record.
	var gatePassed *gatePass
	if gate, taskID := c.gateForTarget(ctx, board, key, to); gate != nil {
		res := c.gateRun(ctx, board, key, to, actor, note, gate)
		if res.Status != "pass" {
			// Fail-closed: the move does not happen, and the run is
			// recorded — every gate run leaves a gate-run event (§6).
			if err := c.gateRecordRefusal(ctx, board, taskID, gate, res); err != nil {
				return nil, err
			}
			return nil, model.Keyf(model.CodeGateFailed, gateRefusalDetail(to, gate, res), key)
		}
		gatePassed = &gatePass{conf: gate, res: res}
	}
	err = store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, wf, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		now := c.clock.Now()
		var callErr error
		out, callErr = c.moveTaskTx(ctx, tx, b, wf, board, key, to, note, ifVersion, actor, opts, now, gatePassed, &seqs)
		return callErr
	})
	if err != nil {
		c.rejectEvent(ctx, board, key, actor, "move -> "+to, err)
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	return out, nil
}

// moveTaskTx applies the move inside the caller's transaction: the move
// body, extracted so the batch face can run many moves in ONE transaction
// (all-or-nothing). The entry keeps the note bound, the pre-end gate (the
// gate runs BEFORE the transaction — the engine's transactions stay pure
// database work), and the post-commit effects (publish); the laws the body
// enforces are unchanged — the batch and the single path run the same code.
// The gate pass is re-checked against the workflow in force (the TOCTOU
// law) inside the transaction.
func (c *Core) moveTaskTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, wf *model.Workflow, board, key, to, note string, ifVersion *int, actor string, opts moveOpts, now time.Time, gate *gatePass, seqs *[]int64) (*model.Task, error) {
	// The mover is a board actor (P4 liveness): every identity-bearing
	// call registers, so who/alive reflect moves, not just claims.
	if err := c.touchAgentTx(ctx, tx, board, actor, now); err != nil {
		return nil, err
	}
	// LIA-527: the target row's version before the reap — the
	// write's own awaiting-merge sync pass must not conflict
	// against its own side effect (versionConflict).
	preVersion := 0
	if pt, err := store.GetTaskByBoardKey(ctx, tx, board, key); err != nil {
		return nil, model.Internalf("load task: %v", err)
	} else if pt != nil {
		preVersion = pt.Version
	}
	if _, err := c.reapClaimsTx(ctx, tx, b, wf, now, seqs); err != nil {
		return nil, err
	}
	t, err := store.GetTaskByBoardKey(ctx, tx, board, key)
	if err != nil {
		return nil, model.Internalf("load task: %v", err)
	}
	if t == nil {
		return nil, taskNotFound(board, key)
	}
	if err := versionConflict(key, ifVersion, preVersion, t.Version); err != nil {
		return nil, err
	}
	// TOCTOU (M12, LIA-142, docs/engine-law.md §6): the
	// pass was earned under the gate declaration the workflow
	// carried when the gate ran; a workflow edit in between is a
	// CONFLICT — the pass does not transfer to a different law.
	if gate != nil {
		cur, _ := wf.Status(to)
		if !gateConfsEqual(gate.conf, cur.Gate) {
			return nil, model.Keyf(model.CodeConflict, "workflow changed during gate evaluation; retry the move", key)
		}
	}
	pm, err := c.planMove(ctx, tx, t, wf, to, note, actor, now, opts)
	if err != nil {
		return nil, err
	}
	// The cost report (LIA-445): a terminal move with a note may
	// carry the agent's report — the pinned `cost:` field, parsed
	// once here (the note is the evidence surface). The value is
	// the row's cost SO FAR (cumulative — a later report
	// overwrites). A non-terminal move never reports (done and
	// handover are the two report surfaces).
	//
	// The structured done-evidence rides the SAME hook (the note is
	// the evidence surface — one law): the note's pinned
	// `evidence:` lines are parsed once here — well-formed lines are
	// stored structured (in note order); malformed attempts are
	// collected for the flag the move posts after it lands
	// (flag-not-refuse: evidence is data, not a gate — the move is
	// never refused over an evidence line). The handover note is NOT
	// an evidence surface: the evidence belongs to the end verdict
	// (the successor reports at done — the cumulative law the cost
	// report carries).
	var evidenceMalformed []string
	if pm.patch.Status != t.Status {
		if toSt, ok := wf.Status(pm.patch.Status); ok && toSt.Role == model.RoleEnd && note != "" {
			if cost, reported := parseCostNote(note); reported {
				pm.patch.Cost = &cost
			}
			if entries, malformed := parseEvidenceNote(note); len(entries) > 0 || len(malformed) > 0 {
				if len(entries) > 0 {
					pm.patch.Evidence = &entries
				}
				evidenceMalformed = malformed
			}
		}
	}
	// The gate's pass record precedes the task-moved event: the
	// activity log reads "the gate passed, then the move landed" in
	// seq order (§6). It carries the kind-gate artifact too (pass
	// only, latest run wins, §9) — the engine's own writer; the
	// patch surface never writes kind gate.
	if gate != nil {
		if err := c.gateCommitTx(ctx, tx, b, t, gate, seqs, now); err != nil {
			return nil, err
		}
	}
	seq, err := c.applyMoveTx(ctx, tx, b, t, pm, now)
	if err != nil {
		return nil, err
	}
	if seq > 0 {
		*seqs = append(*seqs, seq)
	}
	if pm.reflexSeq > 0 {
		*seqs = append(*seqs, pm.reflexSeq)
	}
	// The evidence flag (flag-not-refuse): the move has landed; a
	// note that carried malformed evidence attempts gets ONE
	// board-actor comment naming them on the row's thread (the
	// audit surface — no mention: the flag is for the reviewer and
	// owner reading the row, not a wake). Same transaction: the
	// flag and the move are atomic — the flag never outlives the
	// move it flags.
	if len(evidenceMalformed) > 0 {
		id, err := store.AddComment(ctx, tx, t.ID, boardActor, evidenceFlagBody(evidenceMalformed), "", now)
		if err != nil {
			return nil, err
		}
		cseq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventCommented), boardActor,
			map[string]any{"comment_id": id}, now)
		if err != nil {
			return nil, err
		}
		if cseq > 0 {
			*seqs = append(*seqs, cseq)
		}
	}
	if pm.patch.Status != t.Status {
		if toSt, _ := wf.Status(pm.patch.Status); toSt.Role == model.RoleEnd {
			rseqs, err := c.reflexesTx(ctx, tx, b, wf, t, now)
			if err != nil {
				return nil, err
			}
			*seqs = append(*seqs, rseqs...)
		}
	}
	fresh, err := store.GetTaskByBoardKey(ctx, tx, board, key)
	if err != nil || fresh == nil {
		return nil, model.Internalf("reload task after move: %v", err)
	}
	return c.taskToModel(ctx, tx, fresh)
}

// Unblock returns a blocked task to the status it was blocked from. The
// target is read from the stored blocked_status, so the caller never has to
// know (or guess) it. If the task is not blocked, it is a FORBIDDEN error.
// The optional note rides the unblock transition event (why the row
// re-armed — the exit side of the block-with-reason convention); an empty
// note leaves the event exactly as before.
func (c *Core) Unblock(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error) {
	t, err := store.GetTaskByBoardKey(ctx, c.db, board, key)
	if err != nil {
		return nil, model.Internalf("load task: %v", err)
	}
	if t == nil {
		return nil, taskNotFound(board, key)
	}
	if t.BlockedStatus == nil {
		return nil, model.Keyf(model.CodeForbiddenTransition, "task is not blocked", key)
	}
	return c.MoveTask(ctx, board, key, *t.BlockedStatus, note, ifVersion, actor)
}

// Release returns a held task to the ready pool: the assignee's voluntary
// release (M10, LIA-93). The row is re-armed for any agent — assignee and
// claim TTL cleared, mirroring the unblock-to-ready path. The target is
// the workflow's ready status (Claim.From; workflow validation pins it to
// the ready role), so no face names a status.
//
// Only an active-role row the actor holds is releasable: NOT_ASSIGNEE for
// anyone else on a held row, and FORBIDDEN_TRANSITION for review rows
// (the reviewer's approve/reject and cancel are the review exits), blocked
// rows (unblock is their exit), ready rows (already in the pool — and not
// held), and terminal rows (final).
//
// The event is a task-moved with "release":true (the "unblock":true
// precedent — no new event kind) carrying the optional note. It fires the
// dispatcher's R4 work-ready wake like every deliberate entry into the
// ready role; the reaper's claim-expired event (a different kind) does not
// wake, and does not change — a lapse is not a deliberate release.
func (c *Core) Release(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error) {
	_, wf, err := c.boardAndWorkflow(ctx, c.db, board)
	if err != nil {
		return nil, err
	}
	return c.move(ctx, board, key, wf.Claim.From, note, ifVersion, actor, moveOpts{isRelease: true})
}

// strPtr renders a nullable string for error messages.
func strPtr(s *string) string {
	if s == nil {
		return "(none)"
	}
	return *s
}

func mergeData(base, add map[string]any) map[string]any {
	if base == nil {
		base = map[string]any{}
	}
	for k, v := range add {
		base[k] = v
	}
	return base
}
