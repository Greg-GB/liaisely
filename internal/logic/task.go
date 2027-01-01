// SPDX-License-Identifier: AGPL-3.0-only

// task.go — task lifecycle operations: create, approve, reject, comments,
// and the read surface (get / list / next).
package logic

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// CreateTask inserts a task — or a tree (LIA-450) — in ONE
// transaction: rows, dependency edges, and the task-created events. The
// key is "<board prefix>-<row id>". spec.Status is optional and, when
// set, must be the board's start- or ready-role status ("" = default
// start role).
//
// The tree (spec.Children): every node is created in the same
// transaction — all-or-nothing. A child's parent is its containing node
// (the tree position is the parent; a child naming a different parent is
// a refusal). Keys are assigned depth-first (the root, then each node's
// children in array order). blocked_by is validated unchanged (the key
// must exist on this board); a sibling's row EXISTS in the create
// transaction, so an in-tree blocker is legal (the tree can express its
// own run order); a missing out-of-tree key is the usual refusal. No
// new event kinds: each node logs its own task_created, and a refused
// tree logs the existing task_rejected naming the failing row. A spec
// without children is a single create, byte-for-byte (the same
// validation, the same events, the same error strings).
func (c *Core) CreateTask(ctx context.Context, board string, spec model.TaskSpec, actor string) (*model.Task, error) {
	capBytes, err := c.inputCapBytes(ctx, board)
	if err != nil {
		return nil, err
	}
	var (
		out     *model.Task
		seqs    []int64
		newKey  string // the last assigned key (the reject event may need it)
		nodeErr error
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
		t, err := c.createNodeTx(ctx, tx, b, wf, spec, spec.Parent, "", actor, now, capBytes, &seqs, &newKey)
		if err != nil {
			nodeErr = err
			return err
		}
		out = t
		return nil
	})
	if err != nil {
		c.rejectEvent(ctx, board, newKey, actor, "create", nodeErr)
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	// The routing's create evaluation (R2): a board with a routing
	// table computes the new row's class from the facts it has at
	// create time (the labels, the default; no PR yet). A board with no
	// routing is a no-op (byte-for-byte today). A failure never fails
	// the create — the next evaluation retries.
	if out != nil && out.Key != "" {
		if err := c.reevaluateRouting(ctx, board, out.Key, "create"); err != nil {
			return out, err
		}
	}
	return out, nil
}

// createNodeTx creates ONE node of the atomic create (LIA-450) inside
// the caller's transaction: the same per-node law as a standalone
// create (template, title, status start/ready-only, parent existence and
// non-terminal, blockers existence, ordered-container auto-blockers,
// ready-entry unblocked), with the parent resolved to parentKey — the
// containing node for a child, the spec's own parent for the root.
// path names the node in the tree ("" = the root) for the refusal
// envelope; seqs and newKey are the create's shared accumulators.
// Children are created after the node's own row and event, so a child's
// parent lookup finds its parent inside the transaction.
func (c *Core) createNodeTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, wf *model.Workflow, spec model.TaskSpec, parentKey, path, actor string, now time.Time, capBytes int64, seqs *[]int64, newKey *string) (*model.Task, error) {
	// The refusal envelope (LIA-450): a child's error is named — its
	// address in the tree plus its title — keeping the code; the root's
	// error is untouched (a single create stays byte-for-byte).
	fail := func(err error) (*model.Task, error) {
		if path != "" {
			err = nameNode(path, spec.Title, err)
		}
		return nil, err
	}
	// Template skeleton (M13, LIA-457): per node — the template fills
	// the fields this node's spec leaves empty; an explicit field wins.
	// An unknown name, an invalid name, or an ill-shaped file is a named
	// refusal (BAD_REQUEST) — never a silent raw create.
	if spec.Template != "" {
		tmpl, err := c.templateResolve(b.Key, spec.Template)
		if err != nil {
			return fail(model.BadRequest("task template: " + err.Error()))
		}
		if strings.TrimSpace(spec.Title) == "" {
			spec.Title = tmpl.Title
		}
		if spec.Description == "" {
			spec.Description = tmpl.Description
		}
		if len(spec.Labels) == 0 {
			spec.Labels = tmpl.Labels
		}
	}
	if strings.TrimSpace(spec.Title) == "" {
		return fail(model.BadRequest("title required"))
	}
	if len(spec.Title) > MaxTitleLen {
		return fail(model.BadRequest("title exceeds " + strconv.Itoa(MaxTitleLen) + " chars"))
	}
	if err := checkInputLen("description", spec.Description, capBytes); err != nil {
		return fail(err)
	}
	if spec.Priority < MinPriority || spec.Priority > MaxPriority {
		return fail(model.BadRequest("priority must be " + strconv.Itoa(MinPriority) + ".." + strconv.Itoa(MaxPriority)))
	}
	// The risk level (LIA-575, agent-declared): validated on write,
	// creation-time included — the engine never stores a level it
	// would not gate on. The empty string is the absent value (the
	// low behavior); anything else must be a level name.
	if !model.ValidRisk(spec.Risk) {
		return fail(model.BadRequest("risk must be \"low\", \"medium\", \"high\", or \"\" (absent; the low behavior)"))
	}
	// The checklist (the steps feature, PR 1): agent-declared data —
	// the engine validates the shape on write (a malformed step is a
	// named refusal, never silently dropped), creation-time included.
	if err := ValidateSteps(spec.Steps); err != nil {
		return fail(err)
	}
	if err := ValidatePaths(spec.Paths); err != nil {
		return fail(err)
	}
	// The reviewer identity law, the create door (LIA-836 — the fifth
	// door of the self-review law, the follow-up from LIA-807's
	// review): the row's creator IS the acting agent, so a spec naming
	// that agent as reviewer is refused — the LIA-806 shape (reviewer ==
	// creator) must not be fivable. The other four doors: the claim
	// loop (own review rows), the reflex + fallback pools (the creator
	// exclusion), the patch surface, the approve gate. (The reviewer
	// QUALIFICATION law — registered + reviewer role — is the patch
	// surface's; this door carries the identity arm only, as filed.)
	if spec.Reviewer != "" && spec.Reviewer == actor {
		return fail(model.New(model.CodeForbidden,
			"self-review is not allowed: reviewer must differ from the task's creator ("+actor+")"))
	}
	// The recurrence declaration (LIA-452): validated on write;
	// creation-time only. A declaration on a board that did not opt in
	// is stored but never spawns (the spawner skips the board).
	if spec.Recurrence != nil {
		if err := ValidateRecurrence(spec.Recurrence); err != nil {
			return fail(err)
		}
	}
	if spec.ScheduledWake != nil {
		if err := ValidateScheduledWake(spec.ScheduledWake); err != nil {
			return fail(err)
		}
	}
	startSt, ok := wf.ByRole(model.RoleStart)
	if !ok {
		return fail(model.Internalf("workflow has no start role"))
	}
	statusKey := spec.Status
	if statusKey == "" {
		statusKey = startSt.Key
	}
	st, ok := wf.Status(statusKey)
	if !ok {
		return fail(model.BadRequest("unknown status " + statusKey))
	}
	if st.Role != model.RoleStart && st.Role != model.RoleReady {
		return fail(model.Keyf(model.CodeForbiddenTransition,
			"new tasks may only start in the start or ready role", b.Key+"/"+statusKey))
	}
	// Parent: a child's parent is its containing node — the tree position
	// is the parent; a child naming a different parent is a refusal (the
	// tree is the structure). The parent must exist on this board and not
	// be terminal.
	if path != "" && spec.Parent != "" && spec.Parent != parentKey {
		return fail(model.Keyf(model.CodeBadRequest,
			"tree create: the child's parent is its containing node ("+parentKey+"); naming a different parent ("+spec.Parent+") is a refusal", spec.Parent))
	}
	var parentID *int64
	if parentKey != "" {
		pt, err := store.GetTaskByBoardKey(ctx, tx, b.Key, parentKey)
		if err != nil {
			return fail(model.Internalf("load parent: %v", err))
		}
		if pt == nil {
			return fail(model.NotFound("parent task " + parentKey))
		}
		pSt, ok := wf.Status(pt.Status)
		if !ok || pSt.Role == model.RoleEnd {
			return fail(model.Keyf(model.CodeForbiddenTransition, "parent "+parentKey+" is terminal", pt.Key))
		}
		parentID = &pt.ID
		// The ordered container (M13, LIA-342): when the parent is an
		// ordered container, the new child is auto-blocked on the
		// NEWEST existing sibling — creation order becomes run order
		// (blocked_by is the engine's ordering primitive: a task with
		// open blockers is not claimable). Creation-time only: moving a
		// parent (subtree move) does not re-wire blockers, and manual
		// re-ordering beyond creation order is out of scope.
		if pt.Ordered {
			sib, err := store.NewestSiblingKey(ctx, tx, b.Key, pt.ID)
			if err != nil {
				return fail(model.Internalf("newest sibling: %v", err))
			}
			if sib != "" {
				spec.BlockedBy = append(spec.BlockedBy, sib)
			}
		}
	}
	// Blockers: must exist on this board (the UNCHANGED law — the key
	// must exist on this board; a sibling's row exists in this
	// transaction, so an in-tree blocker is legal and a missing
	// out-of-tree key is the usual refusal). blocker == parent is
	// refused to keep the graph sane (parent blocks child = nonsense).
	for _, bk := range spec.BlockedBy {
		if parentKey != "" && bk == parentKey && parentID != nil {
			return fail(model.Keyf(model.CodeBadRequest,
				"task cannot be blocked by its own parent "+bk, bk))
		}
		bt, err := store.GetTaskByBoardKey(ctx, tx, b.Key, bk)
		if err != nil {
			return fail(model.Internalf("load blocker: %v", err))
		}
		if bt == nil {
			return fail(model.NotFound("blocker task " + bk))
		}
	}
	// The create-time artifacts (LIA-504): the patch-surface validation
	// law (kind whitelist, ref shape, caps) runs before the row write —
	// a malformed list refuses the whole create atomically (the LIA-450
	// envelope names the node). Nil is valid: a row without a declared
	// deliverable is the default.
	if err := ValidateArtifacts(spec.Artifacts, capBytes); err != nil {
		return fail(err)
	}
	// The document-reference law (LIA-679, phase 2): a kind="doc"
	// artifact's ref is internal state — a dangling reference is a
	// write-time error, refused in this transaction before the row
	// lands (a board read never shows a dead document reference).
	if len(spec.Artifacts) > 0 {
		if err := ValidateArtifactDocRefs(ctx, tx, b.Key, spec.Artifacts); err != nil {
			return fail(err)
		}
	}
	id, err := store.NextTaskID(ctx, tx)
	if err != nil {
		return fail(model.Internalf("next task id: %v", err))
	}
	key := b.KeyPrefix + "-" + strconv.FormatInt(id, 10)
	*newKey = key
	row := &store.TaskRow{
		Board:       b.Key,
		Key:         key,
		Title:       spec.Title,
		Description: spec.Description,
		Status:      statusKey,
		Priority:    spec.Priority,
		Risk:        spec.Risk,
		Steps:       spec.Steps,
		Reviewer:    spec.Reviewer,
		Labels:      spec.Labels,
		Artifacts:   spec.Artifacts,
		Paths:       spec.Paths,
		ParentID:    parentID,
		CreatedBy:   actor,
		UpdatedBy:   actor,
		CreatedAt:   now,
		UpdatedAt:   now,
		Due:         spec.Due,
		Ordered:     spec.Ordered,
	}
	if row.Labels == nil {
		row.Labels = []string{}
	}
	if spec.Recurrence != nil {
		rj, err := json.Marshal(spec.Recurrence)
		if err != nil {
			return fail(model.Internalf("encode recurrence: %v", err))
		}
		s := string(rj)
		row.RecurrenceJSON = &s
		// The initial schedule state: run 1 is due at arm + period. A
		// declaration already spent at the arm instant (an until that
		// has passed) stores NULL — armed-looking, never spawning.
		if next, spent := RecurrenceNextDue(spec.Recurrence, now, 0); !spent {
			row.RecurrenceNextDue = next
		}
	}
	if spec.ScheduledWake != nil {
		wj, err := json.Marshal(spec.ScheduledWake)
		if err != nil {
			return fail(model.Internalf("encode scheduled_wake: %v", err))
		}
		s := string(wj)
		row.ScheduledWakeJSON = &s
		// The initial schedule state: fire 1 is the first wall-clock
		// occurrence after the arm instant. A declaration already spent
		// at the arm instant stores NULL — armed-looking, never firing.
		if next, spent := ScheduledWakeNextDue(spec.ScheduledWake, now, 0); !spent {
			row.ScheduledWakeNextDue = next
		}
	}
	if spec.A2AID != "" {
		v := spec.A2AID
		row.A2AID = &v
	}
	if _, err := store.CreateTask(ctx, tx, row, spec.BlockedBy); err != nil {
		return fail(model.Internalf("create task: %v", err))
	}
	// A task created directly in the ready role must already be
	// unblocked (entry to ready requires all blockers terminal).
	if st.Role == model.RoleReady {
		fresh, err := store.GetTaskByBoardKey(ctx, tx, b.Key, key)
		if err != nil || fresh == nil {
			return fail(model.Internalf("reload new task: %v", err))
		}
		if err := c.blockersSatisfied(ctx, tx, fresh, wf); err != nil {
			return fail(err)
		}
	}
	seq, err := c.appendEventTx(ctx, tx, b, id, string(model.EventTaskCreated), actor,
		map[string]any{"task": key, "title": spec.Title, "priority": spec.Priority}, now)
	if err != nil {
		return fail(err)
	}
	*seqs = append(*seqs, seq)
	// The children (LIA-450): created after the node's own row and
	// event, depth-first in array order — the keys are assigned in that
	// order. A child's refusal refuses the whole create (the error
	// already names the child; propagate it unwrapped).
	for i, child := range spec.Children {
		cpath := "children[" + strconv.Itoa(i) + "]"
		if path != "" {
			cpath = path + "." + cpath
		}
		if _, err := c.createNodeTx(ctx, tx, b, wf, child, key, cpath, actor, now, capBytes, seqs, newKey); err != nil {
			return nil, err
		}
	}
	fresh, err := store.GetTaskByBoardKey(ctx, tx, b.Key, key)
	if err != nil || fresh == nil {
		return fail(model.Internalf("reload new task: %v", err))
	}
	return c.taskToModel(ctx, tx, fresh)
}

// nameNode names the failing node of an atomic create (LIA-450): the
// refusal keeps its code; the message gains the node's address in the
// tree plus its title.
func nameNode(path, title string, err error) error {
	if err == nil {
		return nil
	}
	if me, ok := err.(*model.Error); ok {
		return &model.Error{Code: me.Code, Message: path + " (" + title + "): " + me.Message, Key: me.Key, Retryable: me.Retryable}
	}
	return fmt.Errorf("%s (%s): %w", path, title, err)
}

// Approve is the reviewer's end-of-review move: review → primary end.
// The caller must be the task's reviewer (NOT_ASSIGNEE otherwise).
func (c *Core) Approve(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error) {
	return c.reviewMove(ctx, board, key, note, ifVersion, actor, true)
}

// Reject is the reviewer's rejection: review → active, assignee restored
// with a fresh TTL. Requires a note (the reviewer's reason to work from).
func (c *Core) Reject(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error) {
	if note == "" {
		return nil, model.Keyf(model.CodeNoteRequired, "rejection requires a note", key)
	}
	return c.reviewMove(ctx, board, key, note, ifVersion, actor, false)
}

// reviewMove runs the shared approve/reject validation around planMove.
func (c *Core) reviewMove(ctx context.Context, board, key, note string, ifVersion *int, actor string, approve bool) (*model.Task, error) {
	// The note bound (M13, LIA-318, per-board LIA-339): reviewMove has
	// its own transaction (it does not run through move), so the entry
	// is capped here.
	capBytes, err := c.inputCapBytes(ctx, board)
	if err != nil {
		return nil, err
	}
	if err := checkInputLen("note", note, capBytes); err != nil {
		return nil, err
	}
	verb := "approve"
	if !approve {
		verb = "reject"
	}
	var (
		out  *model.Task
		seqs []int64
	)
	// Pre-end gate (M12, LIA-142, docs/engine-law.md §6): the
	// approve path targets the primary end — the same pre-transaction
	// hook as move(). Reject targets the active role, which can never
	// carry a gate, so the hook is approve-only. A pass is re-checked
	// against the law it was earned under inside the transaction (TOCTOU).
	var gatePassed *gatePass
	if approve {
		if gate, taskID, endKey := c.gateForEnd(ctx, board, key); gate != nil {
			res := c.gateRun(ctx, board, key, endKey, actor, note, gate)
			if res.Status != "pass" {
				if err := c.gateRecordRefusal(ctx, board, taskID, gate, res); err != nil {
					return nil, err
				}
				return nil, model.Keyf(model.CodeGateFailed, gateRefusalDetail(endKey, gate, res), key)
			}
			gatePassed = &gatePass{conf: gate, res: res}
		}
	}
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
		if ifVersion != nil && *ifVersion != t.Version {
			return model.Keyf(model.CodeVersionConflict,
				"task changed (version "+strconv.Itoa(t.Version)+", got "+strconv.Itoa(*ifVersion)+"); re-read and retry", key)
		}
		st, ok := wf.Status(t.Status)
		if !ok || st.Role != model.RoleReview {
			return model.Keyf(model.CodeForbiddenTransition, verb+" requires the task to be in the review role", key)
		}
		if t.Reviewer == "" {
			return model.Keyf(model.CodeForbiddenTransition, "task has no reviewer; "+verb+" not applicable", key)
		}
		// The reviewer gate: only the reviewer may approve/reject. The
		// operator (LIA-282) is above it — the owner's verdict stands
		// over the review gate, like every other actor-scoped check.
		if actor != t.Reviewer && !c.isOperatorActor(ctx, tx, actor) {
			return model.Keyf(model.CodeNotAssignee, "only the reviewer ("+t.Reviewer+") may "+verb+" this task", key)
		}
		// No self-review at the approval choke point (LIA-7, LIA-429,
		// LIA-807 — the LIA-418 instance): the assignee AND the creator
		// may not approve their own row, however the reviewer field got
		// set. The other surfaces each close their own door (the claim
		// loop skips a creator's review rows; the patch surface refuses
		// reviewer == assignee or creator; the reflex and the fallback
		// pool exclude the creator — LIA-807), but the fields can be set
		// before the claim — filed with reviewer=X, then claimed by X —
		// so the approval gate is the last line. The creator arm closes
		// the LIA-806 shape: an UNCLAIMED review row whose reviewer is
		// its creator passes the assignee check alone (the row was never
		// claimed, so assignee is empty) and self-approves into an
		// unresolvable loop. Approve only: a self-reject merely returns
		// the row to work; it cannot reach the end. The operator
		// (LIA-282) stands over actor-scoped checks, like the reviewer
		// gate above.
		if approve && !c.isOperatorActor(ctx, tx, actor) {
			if t.Assignee != "" && actor == t.Assignee {
				return model.Keyf(model.CodeForbidden,
					"self-review refused: the assignee ("+t.Assignee+") may not approve their own task — reassign the reviewer to a different agent, or use the operator surface", key)
			}
			if t.CreatedBy != "" && actor == t.CreatedBy {
				return model.Keyf(model.CodeForbidden,
					"self-review refused: the creator ("+t.CreatedBy+") may not approve their own task — the review reflex and the fallback pool name a different agent (or the operator surface stands over the gate)", key)
			}
		}
		opts := moveOpts{}
		if approve {
			opts.viaApprove = true
		} else {
			opts.viaReject = true
		}
		var to string
		if approve {
			endSt, err := wf.PrimaryEnd()
			if err != nil {
				return model.Internalf("primary end: %v", err)
			}
			to = endSt.Key
			// Approve carries the evidence for a requires_note end status.
		} else {
			activeSt, ok := wf.ByRole(model.RoleActive)
			if !ok {
				return model.Internalf("workflow has no active role")
			}
			to = activeSt.Key
		}
		// TOCTOU (M12, LIA-142, docs/engine-law.md §6): the
		// pass was earned under the gate declaration the workflow
		// carried when the gate ran; a workflow edit in between is a
		// CONFLICT — the pass does not transfer to a different law.
		if gatePassed != nil {
			cur, _ := wf.Status(to)
			if !gateConfsEqual(gatePassed.conf, cur.Gate) {
				return model.Keyf(model.CodeConflict, "workflow changed during gate evaluation; retry the move", key)
			}
		}
		pm, err := c.planMove(ctx, tx, t, wf, to, note, actor, now, opts)
		if err != nil {
			return err
		}
		if approve {
			pm.kind = model.EventApproved
			pm.data = mergeData(pm.data, map[string]any{})
		}
		// The gate-run event (pass) precedes the approved event: the
		// activity log reads "the gate passed, then the approval landed"
		// in seq order (§6).
		if gatePassed != nil {
			gseq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventGateRun), boardActor, dataJSON(gateEventData(gatePassed.conf, gatePassed.res)), now)
			if err != nil {
				return err
			}
			seqs = append(seqs, gseq)
		}
		seq, err := c.applyMoveTx(ctx, tx, b, t, pm, now)
		if err != nil {
			return err
		}
		if seq > 0 {
			seqs = append(seqs, seq)
		}
		// The kind-gate artifact (pass only, latest run wins, §9): the
		// engine's own writer — the patch surface never writes kind gate.
		if gatePassed != nil {
			if err := c.writeGateArtifactTx(ctx, tx, t, gatePassed); err != nil {
				return err
			}
		}
		if approve {
			if toSt, _ := wf.Status(to); toSt.Role == model.RoleEnd {
				rseqs, err := c.reflexesTx(ctx, tx, b, wf, t, now)
				if err != nil {
					return err
				}
				seqs = append(seqs, rseqs...)
			}
		}
		fresh, err := store.GetTaskByBoardKey(ctx, tx, board, key)
		if err != nil || fresh == nil {
			return model.Internalf("reload task after "+verb+": %v", err)
		}
		out, err = c.taskToModel(ctx, tx, fresh)
		return err
	})
	if err != nil {
		c.rejectEvent(ctx, board, key, actor, verb, err)
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	return out, nil
}

// AddComment posts a comment. at names the mentioned agent and produces a
// mention event so the mention shows up in that agent's stream.
func (c *Core) AddComment(ctx context.Context, board, key, body, at, actor string) (*model.Comment, error) {
	if strings.TrimSpace(body) == "" {
		return nil, model.BadRequest("comment body required")
	}
	capBytes, err := c.inputCapBytes(ctx, board)
	if err != nil {
		return nil, err
	}
	if err := checkInputLen("comment body", body, capBytes); err != nil {
		return nil, err
	}
	var (
		out  *model.Comment
		seqs []int64
	)
	err = store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, wf, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		now := c.clock.Now()
		var callErr error
		out, callErr = c.addCommentTx(ctx, tx, b, wf, board, key, body, at, actor, now, &seqs)
		return callErr
	})
	if err != nil {
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	return out, nil
}

// addCommentTx applies the comment inside the caller's transaction: the
// AddComment body, extracted so the batch face can run comments in ONE
// transaction (all-or-nothing). The entry keeps the body-bound checks and
// the post-commit publish; the laws the body enforces are unchanged — the
// batch and the single path run the same code.
func (c *Core) addCommentTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, wf *model.Workflow, board, key, body, at, actor string, now time.Time, seqs *[]int64) (*model.Comment, error) {
	if err := c.touchAgentTx(ctx, tx, board, actor, now); err != nil {
		return nil, err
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
	// Claim heartbeat (LIA-9): the claim TTL exists to detect a worker
	// who stopped. A comment by the task's current assignee, while the
	// task is in the active role, is evidence of work — refresh the
	// TTL so an actively worked task is never released under its
	// worker. Non-assignee comments never touch the claim, and tasks
	// outside the active role have no claim TTL to refresh (reap
	// targets Claim.To only). Re-claiming (the move path) remains the
	// other explicit heartbeat.
	if t.Assignee != "" && t.Assignee == actor && t.Status == wf.Claim.To {
		if err := store.TouchClaimExpiry(ctx, tx, t.ID, claimTTL(wf, now)); err != nil {
			return nil, model.Internalf("refresh claim: %v", err)
		}
	}
	id, err := store.AddComment(ctx, tx, t.ID, actor, body, at, now)
	if err != nil {
		return nil, model.Internalf("add comment: %v", err)
	}
	seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventCommented), actor,
		map[string]any{"comment_id": id}, now)
	if err != nil {
		return nil, err
	}
	*seqs = append(*seqs, seq)
	if at != "" {
		seq, err = c.appendEventTx(ctx, tx, b, t.ID, string(model.EventMentioned), actor,
			map[string]any{"at": at, "comment_id": id}, now)
		if err != nil {
			return nil, err
		}
		*seqs = append(*seqs, seq)
		if c.obs != nil {
			c.obs.OnMention(at)
		}
	}
	// The failing-wake audit trail (M13, LIA-348, the mark retired
	// by LIA-713): a mention that resolves to no agent (and no
	// account) in the board's scope goes nowhere — the wake is
	// silent. The comment is NOT refused (a typo in a mention must
	// not break the comment); the unresolved names leave ONE
	// durable mention-unresolved event, the audit trail of the
	// failed wake (autonomy design §4b). The event carries no
	// attention mark: an unresolved name is unresolvable history,
	// not a pending decision (the mark's law — a halt signal an
	// actor can resolve — does not reach a name no live actor can
	// resolve). Resolved mentions stay byte-for-byte on today's
	// wake path (no event, no mark).
	if names := mentionNames(at, body); len(names) > 0 {
		isResolved, err := boardMentionResolver(ctx, tx, board)
		if err != nil {
			return nil, model.Internalf("list roster: %v", err)
		}
		var unresolved []string
		for _, n := range names {
			if !isResolved(n) {
				unresolved = append(unresolved, n)
			}
		}
		if len(unresolved) > 0 {
			seq, err = c.appendEventTx(ctx, tx, b, t.ID,
				string(model.EventMentionUnresolved), actor,
				map[string]any{"names": unresolved, "comment_id": id}, now)
			if err != nil {
				return nil, err
			}
			*seqs = append(*seqs, seq)
		}
	}
	var atPtr *string
	if at != "" {
		atPtr = &at
	}
	return &model.Comment{ID: id, CommentSeq: id, Task: key, Author: actor, Body: body, At: atPtr, CreatedAt: now}, nil
}

// GetTask returns the task context pack: task + last 20 comments + last 20
// activity events (the resume surface, plan §5 UC5).
// GetTask reads one task's full context: the task, its last 20 comments,
// its last 20 events, and its PR facts. When the reading agent is named
// (actor), the read stamps the thread-read watermark (LIA-681): the
// attention projection treats a @mention at or below the watermark as
// seen — the read is the acknowledgment. An empty actor (an anonymous
// read) stamps nothing.
func (c *Core) GetTask(ctx context.Context, board, key, actor string) (*model.TaskState, error) {
	t, err := c.loadTaskRow(ctx, board, key)
	if err != nil {
		return nil, err
	}
	task, err := c.taskToModel(ctx, c.db, t)
	if err != nil {
		return nil, err
	}
	// The container read (M13, LIA-342): a task that HAS children carries
	// its counts — children_total and children_closed (a child in an end
	// role counts as closed; a cancelled child closes the container). A
	// task with no children is byte-for-byte: the fields stay nil.
	if _, wf, err := c.boardAndWorkflow(ctx, c.db, board); err != nil {
		return nil, err
	} else if total, closed, err := store.CountChildren(ctx, c.db, t.Board, t.ID, endKeys(wf)); err != nil {
		return nil, model.Internalf("count children: %v", err)
	} else if total > 0 {
		task.ChildrenTotal = &total
		task.ChildrenClosed = &closed
	}
	crows, _, err := store.ListComments(ctx, c.db, t.ID, 20, 0)
	if err != nil {
		return nil, model.Internalf("list comments: %v", err)
	}
	// The thread-read watermark (LIA-681): a named read records how far
	// it saw (the highest comment id in the read). Best-effort — a
	// watermark failure never fails the read.
	if actor != "" {
		var maxID int64
		for _, r := range crows {
			if r.ID > maxID {
				maxID = r.ID
			}
		}
		_ = store.UpsertThreadRead(ctx, c.db, t.ID, actor, maxID, c.clock.Now())
	}
	comments := make([]model.Comment, 0, len(crows))
	for _, r := range crows {
		var at *string
		if r.At != nil {
			at = r.At
		}
		comments = append(comments, model.Comment{ID: r.ID, CommentSeq: r.ID, Task: t.Key, Author: r.Author, Body: r.Body, At: at, CreatedAt: r.CreatedAt})
	}
	evs, err := store.EventsForTask(ctx, c.db, t.ID, 20)
	if err != nil {
		return nil, model.Internalf("list events: %v", err)
	}
	events := make([]model.Event, 0, len(evs))
	for _, e := range evs {
		events = append(events, toModelEvent(e))
	}
	facts, err := store.ListPRFacts(ctx, c.db, board, key)
	if err != nil {
		return nil, model.Internalf("list pr facts: %v", err)
	}
	prFacts := make([]model.PRFact, 0, len(facts))
	for _, r := range facts {
		prFacts = append(prFacts, toModelPRFact(r))
	}
	return &model.TaskState{Task: task, Comments: comments, Activity: events, PRFacts: prFacts}, nil
}

// ListTasks returns one page of filtered tasks. limit clamps to
// [1, MaxListLimit]; cursor is an offset (see store.ListTasks).
// terminalStatuses returns the board's end-role status keys — the rows a
// default (open-only) list read hides (LIA-1270). The end-role set is the
// workflow's own (done, cancelled, and any custom end status); the
// internal rollup reads never call this (they need the terminal rows).
func (c *Core) terminalStatuses(ctx context.Context, board string) ([]string, error) {
	_, wf, err := c.boardAndWorkflow(ctx, c.db, board)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, st := range wf.Statuses {
		if st.Role == model.RoleEnd {
			out = append(out, st.Key)
		}
	}
	return out, nil
}

// appendStatusNotIn unions the exclusion set without aliasing the base
// slice (the union read reuses one filter across boards; a duplicate in a
// NOT IN list is harmless, so no dedup). skip names a status to leave out of
// extra: when the caller filters by an explicit status, that status is the
// row they asked for, so the open-only terminal exclusion must not also drop
// it — otherwise a terminal status filter ANDs "status = done" with
// "status NOT IN (done, cancelled)" and the read returns nothing. An empty
// skip (no status filter) excludes the whole set, the open-work default.
func appendStatusNotIn(base, extra []string, skip string) []string {
	out := make([]string, 0, len(base)+len(extra))
	out = append(out, base...)
	for _, s := range extra {
		if s == skip {
			continue
		}
		out = append(out, s)
	}
	return out
}

func (c *Core) ListTasks(ctx context.Context, board string, f model.TaskFilter, limit, cursor int) (*model.Page[model.Task], error) {
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	if f.OpenOnly {
		// The open-only default (LIA-1270): resolve the board's end-role
		// statuses and push the exclusion into the query.
		terminal, err := c.terminalStatuses(ctx, board)
		if err != nil {
			return nil, err
		}
		f.StatusNotIn = appendStatusNotIn(f.StatusNotIn, terminal, f.Status)
	}
	rows, next, err := store.ListTasks(ctx, c.db, board, f, limit, cursor)
	if err != nil {
		return nil, model.Internalf("list tasks: %v", err)
	}
	items := make([]model.Task, 0, len(rows))
	for _, r := range rows {
		m, err := c.taskToModel(ctx, c.db, r)
		if err != nil {
			return nil, err
		}
		items = append(items, *m)
	}
	page := &model.Page[model.Task]{Items: items}
	if next > 0 {
		n := strconv.Itoa(next)
		page.NextCursor = &n
	}
	return page, nil
}

// SearchTasks returns one page of board tasks matching every search term
// of q (LIA-249): each whitespace-separated term matches as a phrase,
// all terms required, ranked by BM25, ties by task id. An empty q
// returns an empty page (the documented law — never a full scan). limit
// clamps to [1, MaxListLimit]; cursor is an offset (see store.SearchTasks).
func (c *Core) SearchTasks(ctx context.Context, board, q string, limit, cursor int) (*model.Page[model.Task], error) {
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	rows, next, err := store.SearchTasks(ctx, c.db, board, q, limit, cursor)
	if err != nil {
		return nil, model.Internalf("search tasks: %v", err)
	}
	items := make([]model.Task, 0, len(rows))
	for _, r := range rows {
		m, err := c.taskToModel(ctx, c.db, r)
		if err != nil {
			return nil, err
		}
		items = append(items, *m)
	}
	page := &model.Page[model.Task]{Items: items}
	if next > 0 {
		n := strconv.Itoa(next)
		page.NextCursor = &n
	}
	return page, nil
}

// ListComments returns one page of a task's comments, newest first.
func (c *Core) ListComments(ctx context.Context, board, key string, limit, cursor int) (*model.Page[model.Comment], error) {
	t, err := c.loadTaskRow(ctx, board, key)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	rows, next, err := store.ListComments(ctx, c.db, t.ID, limit, cursor)
	if err != nil {
		return nil, model.Internalf("list comments: %v", err)
	}
	items := make([]model.Comment, 0, len(rows))
	for _, r := range rows {
		var at *string
		if r.At != nil {
			at = r.At
		}
		items = append(items, model.Comment{ID: r.ID, CommentSeq: r.ID, Task: t.Key, Author: r.Author, Body: r.Body, At: at, CreatedAt: r.CreatedAt})
	}
	page := &model.Page[model.Comment]{Items: items}
	if next > 0 {
		n := strconv.Itoa(next)
		page.NextCursor = &n
	}
	return page, nil
}

// NextTask peeks the best ready task without claiming it (priority desc,
// oldest created, unassigned, blockers satisfied). The selection runs in a
// write transaction so the lazy reap first clears any expired claims — a
// stale claim never hides the real next task.
func (c *Core) NextTask(ctx context.Context, board, actor string) (*model.Task, error) {
	var (
		out  *model.Task
		seqs []int64
	)
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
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
		readySt, ok := wf.ByRole(model.RoleReady)
		if !ok {
			return model.Internalf("workflow has no ready role")
		}
		cands, _, err := store.ListTasks(ctx, tx, board, model.TaskFilter{Status: readySt.Key}, 1000, 0)
		if err != nil {
			return model.Internalf("list ready tasks: %v", err)
		}
		for _, cand := range cands {
			if cand.Assignee != "" {
				continue
			}
			if isOwnReviewRow(cand, actor) {
				// No-self-review law: the peek must skip the same rows
				// Claim does — peek and claim never disagree.
				continue
			}
			if err := c.blockersSatisfied(ctx, tx, cand, wf); err != nil {
				continue
			}
			m, err := c.taskToModel(ctx, tx, cand)
			if err != nil {
				return err
			}
			out = m
			return nil
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	return out, nil
}

// loadTaskRow loads a task or NotFound.
// taskNotFound names the board that was searched (LIA-825): on a multi-board
// deployment sharing a key prefix, a task key that exists only on another
// board failed with a message that did NOT name the board — the operator
// burned time suspecting an engine bug (transient NOT_FOUND, ghost
// instances) before finding the omitted board param. The dispatcher already
// words it this way ("task %s not found on board %s"); every task-scoped
// NOT_FOUND now does too. The key rides the error's key field as before.
func taskNotFound(board, key string) *model.Error {
	return model.Keyf(model.CodeNotFound, "task "+key+" not found on board "+board, key)
}

func (c *Core) loadTaskRow(ctx context.Context, board, key string) (*store.TaskRow, error) {
	t, err := store.GetTaskByBoardKey(ctx, c.db, board, key)
	if err != nil {
		return nil, model.Internalf("load task: %v", err)
	}
	if t == nil {
		return nil, taskNotFound(board, key)
	}
	return t, nil
}

// toModelEvent converts a store event to the canonical wire event.
func toModelEvent(e *store.Event) model.Event {
	data, err := e.Data()
	if err != nil {
		data = map[string]any{}
	}
	ev := model.Event{
		Seq:   e.Seq,
		At:    e.At,
		Board: e.Board,
		Task:  e.TaskKey,
		Kind:  model.EventKind(e.Kind),
		Actor: e.Actor,
		Data:  data,
	}
	return ev
}
