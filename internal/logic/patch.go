// SPDX-License-Identifier: AGPL-3.0-only

// patch.go — field updates (REST: PATCH .../tasks/{key}).
//
// A patch may change the status (the full transition law applies, including
// the review gate and evidence notes), the priority, the reviewer, the
// labels, the paths (the declared scope, M11 LIA-127), the artifacts, and
// the text (title/description — the amend, M13 LIA-345) — any subset, in
// ONE transaction. The event law (plan P5: every mutation → one event per mutation kind):
//
//   - status change  → "task-moved"
//   - fields only    → "task-patched" (skipped when the only change is the
//     text amend — that change records its own event)
//   - text amend     → "task-amended" (written in either case, even beside
//     a status change; data = the fields changed, names only)
//
// The amend law: title and description are editable ONLY while the row is
// unclaimed (no assignee) and carries no artifacts — the moment a claim or
// an artifact lands, the text locks (text an agent can read while working
// must not move under it). Refusal: AMEND_FORBIDDEN (409 class, not
// retryable), the row untouched. An empty title is BAD_REQUEST; an empty
// description clears it.
//
// Optimistic concurrency is mandatory by contract (§18.3: version REQUIRED);
// a stale version is VERSION_CONFLICT and changes nothing.
package logic

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// TaskPatch is the mutable subset of a task (see the file comment). Nil
// pointers mean "not provided".
type TaskPatch struct {
	Status string `json:"status,omitempty"`
	// Note carries the evidence/reason text for a status change: the done
	// evidence (end role with requires_note) or the block reason (blocked
	// role). Empty for field-only patches.
	Note     string    `json:"note,omitempty"`
	Priority *int      `json:"priority,omitempty"`
	Reviewer *string   `json:"reviewer,omitempty"`
	Labels   *[]string `json:"labels,omitempty"`
	// Paths — the declared scope (M11, LIA-127, autonomy §2 fear 3): the
	// repo-relative path globs the task's work may touch. Replaced whole;
	// an empty list clears the declaration (back to the default scope).
	// Validated on write (ValidatePaths); settable by the assignee only
	// (non-assignee → NOT_ASSIGNEE), like artifacts.
	Paths *[]string `json:"paths,omitempty"`
	// Artifacts — the deliverable references (M8 D5, LIA-10). Replaced
	// whole; an empty list clears them. Settable by the assignee only
	// (non-assignee → NOT_ASSIGNEE).
	Artifacts *[]model.Artifact `json:"artifacts,omitempty"`
	// Due — the task's own schedule (LIA-248): the wire form is an
	// ISO-8601 (RFC3339) string. nil = unchanged; empty string = clear
	// (back to unscheduled); any other value must parse or the patch is
	// BAD_REQUEST. Settable like priority and reviewer (not
	// assignee-only): scheduling is board data, not a claim on one's own
	// work.
	Due *string `json:"due,omitempty"`
	// Title / Description — the text amend (M13, LIA-345): nil =
	// unchanged. Editable ONLY while the row is unclaimed (no assignee)
	// and carries no artifacts — the moment a claim or an artifact
	// lands, the text locks (the audit law: text an agent can read while
	// working must not move under it). A provided empty title is
	// BAD_REQUEST; an empty description clears it.
	Title       *string `json:"title,omitempty"`
	Description *string `json:"description,omitempty"`
	// Risk — the risk level (LIA-575): nil = unchanged, a non-nil
	// pointer to "" clears it back to absent (the low behavior).
	// Settable by the assignee only (the assignee declares the row's
	// risk — a claim on its own work), like artifacts and paths;
	// the engine validates the value on write (BAD_REQUEST otherwise).
	Risk *string `json:"risk,omitempty"`
	// Steps — the checklist (the steps feature, PR 1): nil = unchanged,
	// a non-nil pointer to an empty list clears it (back to no
	// checklist). Settable by the assignee only (the assignee declares
	// the row's work shape), like artifacts, paths, and risk; the
	// engine validates the shape on write (a malformed step is a named
	// refusal, never silently dropped).
	Steps *[]model.Step `json:"steps,omitempty"`
	// WorkingMemory — the row's living current-state note:
	// nil = unchanged, a non-nil pointer to "" clears it back to absent.
	// Assignee-only (the standing class with artifacts, paths, risk, and
	// steps — the assignee keeps the row's mid-work state); the engine
	// bounds the length on write.
	WorkingMemory *string `json:"working_memory,omitempty"`
}

// ParseDue parses the schedule's wire form (LIA-248): an ISO-8601
// (RFC3339) instant. A non-parseable string is the canonical
// BAD_REQUEST; every face (REST, remote client, CLI, MCP) parses with
// this one law.
func ParseDue(s string) (*time.Time, error) {
	d, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, model.BadRequest("due must be an ISO-8601 (RFC3339) timestamp, e.g. 2026-11-16T12:00:00Z")
	}
	return &d, nil
}

// patchSummary names the fields a patch touches — the attempted-change
// summary the mutation-rejected event records when the board says no.
func patchSummary(p TaskPatch) string {
	var f []string
	if p.Status != "" {
		f = append(f, "status")
	}
	if p.Note != "" {
		f = append(f, "note")
	}
	if p.Priority != nil {
		f = append(f, "priority")
	}
	if p.Reviewer != nil {
		f = append(f, "reviewer")
	}
	if p.Labels != nil {
		f = append(f, "labels")
	}
	if p.Paths != nil {
		f = append(f, "paths")
	}
	if p.Artifacts != nil {
		f = append(f, "artifacts")
	}
	if p.Due != nil {
		f = append(f, "due")
	}
	if p.Risk != nil {
		f = append(f, "risk")
	}
	if p.Steps != nil {
		f = append(f, "steps")
	}
	if p.WorkingMemory != nil {
		f = append(f, "working_memory")
	}
	if p.Title != nil {
		f = append(f, "title")
	}
	if p.Description != nil {
		f = append(f, "description")
	}
	if len(f) == 0 {
		return "patch"
	}
	return "patch " + strings.Join(f, ",")
}

// PatchTask applies a validated patch. ifVersion must be non-nil (§18.3).
func (c *Core) PatchTask(ctx context.Context, board, key string, p TaskPatch, ifVersion *int, actor string) (*model.Task, error) {
	if ifVersion == nil {
		return nil, model.BadRequest("version required (optimistic concurrency)")
	}
	due, err := c.validatePatch(ctx, board, p)
	if err != nil {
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
		var callErr error
		out, callErr = c.patchTaskTx(ctx, tx, b, wf, board, key, p, ifVersion, actor, due, now, &seqs)
		return callErr
	})
	if err != nil {
		c.rejectEvent(ctx, board, key, actor, patchSummary(p), err)
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	// The routing's patch evaluation (R2): a patch that touches a fact
	// the table reads (a label, a PR artifact, the reviewer — the
	// owner's naming) re-evaluates the row; the no-churn law keeps an
	// unchanged answer silent. A board with no routing is a no-op.
	// A failure never fails the patch — the next evaluation retries.
	if out != nil && (p.Labels != nil || p.Artifacts != nil || p.Reviewer != nil) {
		if err := c.reevaluateRouting(ctx, board, key, "patch"); err != nil {
			return out, err
		}
	}
	return out, nil
}

// validatePatch is the PatchTask entry's field validation, extracted so
// the batch face runs the SAME checks before its transaction (the batch
// validates every call up front — a bad call refuses the batch before any
// gate runs). The if_version presence check stays at the entries (the
// batch's if_version may be a "$N.version" reference, resolved inside the
// transaction). Returns the parsed due instant (nil = unchanged/clear).
func (c *Core) validatePatch(ctx context.Context, board string, p TaskPatch) (*time.Time, error) {
	if p.Priority != nil && (*p.Priority < MinPriority || *p.Priority > MaxPriority) {
		return nil, model.BadRequest("priority must be 0..5")
	}
	if p.Risk != nil && !model.ValidRisk(*p.Risk) {
		return nil, model.BadRequest("risk must be \"low\", \"medium\", \"high\", or \"\" (absent; the low behavior)")
	}
	if p.Steps != nil {
		if err := ValidateSteps(*p.Steps); err != nil {
			return nil, err
		}
	}
	if p.Artifacts != nil {
		capBytes, err := c.inputCapBytes(ctx, board)
		if err != nil {
			return nil, err
		}
		if err := ValidateArtifacts(*p.Artifacts, capBytes); err != nil {
			return nil, err
		}
	}
	if p.Paths != nil {
		if err := ValidatePaths(*p.Paths); err != nil {
			return nil, err
		}
	}
	// WorkingMemory — the free-text bound (the same board cap the note
	// and description ride); an empty value (the clear) passes.
	if p.WorkingMemory != nil {
		capBytes, err := c.inputCapBytes(ctx, board)
		if err != nil {
			return nil, err
		}
		if err := checkInputLen("working_memory", *p.WorkingMemory, capBytes); err != nil {
			return nil, err
		}
	}
	// Due — parse once at the edge; the engine keeps a typed instant
	// (empty = clear). Invalid strings never reach the store.
	var due *time.Time
	if p.Due != nil && *p.Due != "" {
		d, err := ParseDue(*p.Due)
		if err != nil {
			return nil, err
		}
		due = d
	}
	// The amend's text bounds (M13, LIA-345): a task with no title is
	// broken (create requires one), so an amend to an empty title is a
	// client error; an empty description is legal (it clears the text).
	// The free-text entry bounds (M13, LIA-318/LIA-339) ride the amend
	// like every other free-text mutation: the board's cap on the
	// description, the create's title bound on the title.
	if p.Title != nil {
		if *p.Title == "" {
			return nil, model.BadRequest("title cannot be empty")
		}
		if len(*p.Title) > MaxTitleLen {
			return nil, model.BadRequest("title exceeds " + strconv.Itoa(MaxTitleLen) + " chars")
		}
	}
	if p.Note != "" || p.Description != nil {
		capBytes, err := c.inputCapBytes(ctx, board)
		if err != nil {
			return nil, err
		}
		if p.Note != "" {
			if err := checkInputLen("note", p.Note, capBytes); err != nil {
				return nil, err
			}
		}
		if p.Description != nil {
			if err := checkInputLen("description", *p.Description, capBytes); err != nil {
				return nil, err
			}
		}
	}
	return due, nil
}

// patchTaskTx applies the patch inside the caller's transaction: the
// PatchTask body, extracted so the batch face can run many patches in ONE
// transaction (all-or-nothing). The entry keeps the pure validation (the
// argument bounds and cap checks) and the post-commit effects (publish,
// routing re-evaluation); the laws the body enforces are unchanged — the
// batch and the single path run the same code.
func (c *Core) patchTaskTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, wf *model.Workflow, board, key string, p TaskPatch, ifVersion *int, actor string, due *time.Time, now time.Time, seqs *[]int64) (*model.Task, error) {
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
	// The document-reference law (LIA-679, phase 2): a kind="doc"
	// artifact's ref is internal state — a dangling reference is a
	// write-time error, refused in this transaction before the
	// patch lands (a board read never shows a dead document
	// reference).
	if p.Artifacts != nil {
		if err := ValidateArtifactDocRefs(ctx, tx, b.Key, *p.Artifacts); err != nil {
			return nil, err
		}
	}
	if err := versionConflict(key, ifVersion, preVersion, t.Version); err != nil {
		return nil, err
	}
	// The amend law (M13, LIA-345): title and description are
	// editable ONLY while the row is unclaimed (no assignee) and
	// carries no artifacts. The moment a claim or an artifact lands,
	// the text locks — text an agent can read while working must not
	// move under it. Absolute: no operator override (the operator's
	// declaration rights cover artifacts/paths, not a worker's text).
	if p.Title != nil || p.Description != nil {
		if t.Assignee != "" || len(t.Artifacts) > 0 {
			return nil, model.Keyf(model.CodeAmendForbidden,
				"amend refused: the task's text is locked (claimed or artifact-carrying rows keep their filed text)", key)
		}
	}
	// Reviewer identity law: no self-review. Setting the reviewer to
	// the acting agent, to the task's current assignee, or to the
	// task's creator would let one agent approve its own work (task.go
	// only enforces "only the reviewer may approve"). The creator arm
	// is LIA-807: naming the creator as reviewer of their own row is
	// the LIA-806 deadlock shape (reviewer == creator on an unclaimed
	// row — the approve gate then refuses the only legal reviewer).
	// Clearing the reviewer (empty string) is a plain field update.
	if p.Reviewer != nil && *p.Reviewer != "" {
		if *p.Reviewer == actor {
			return nil, model.Keyf(model.CodeForbidden,
				"self-review is not allowed: reviewer must differ from the acting agent ("+actor+")", key)
		}
		if t.Assignee != "" && *p.Reviewer == t.Assignee {
			return nil, model.Keyf(model.CodeForbidden,
				"self-review is not allowed: reviewer must differ from the task's assignee ("+t.Assignee+")", key)
		}
		if t.CreatedBy != "" && *p.Reviewer == t.CreatedBy {
			return nil, model.Keyf(model.CodeForbidden,
				"self-review is not allowed: reviewer must differ from the task's creator ("+t.CreatedBy+")", key)
		}
		// Reviewer qualification law (LIA-441): the two laws the LIA-7
		// PR deferred. The reviewer is a REGISTERED agent (the roster
		// is the reviewer's only source — an unregistered string would
		// sit in review forever, nameless to the reflex) and carries
		// the reviewer ROLE (the positive half of the qualification;
		// LIA-7's identity guard stays orthogonal and unchanged).
		// FORBIDDEN, each error names the missing property.
		agent, err := store.GetAgent(ctx, tx, *p.Reviewer)
		if err != nil {
			return nil, model.Internalf("load reviewer %s: %v", *p.Reviewer, err)
		}
		if agent == nil {
			return nil, model.Keyf(model.CodeForbidden,
				"reviewer "+*p.Reviewer+" is not a registered agent: the roster is the reviewer's only source (register it with the shared token first)", key)
		}
		if !slices.Contains(agent.Roles, model.RoleReviewer) {
			return nil, model.Keyf(model.CodeForbidden,
				"reviewer "+*p.Reviewer+" does not carry the reviewer role", key)
		}
	}

	// Assignee-only declarations (M8 D5, LIA-10 / M11, LIA-127 /
	// M13, LIA-575): the artifact references, the declared scope,
	// the risk level, and the checklist are settable by the
	// task's assignee only — claims about one's own work (the PR
	// the work lands in, the paths the work touches, the risk the
	// work carries, the steps the work comprises). A non-assignee
	// (including an unclaimed task) gets NOT_ASSIGNEE and the row
	// is untouched (the standing U6 class). The operator
	// (LIA-282) may set declarations on any row — the owner's
	// record of a dead assignee's work, for instance.
	if (p.Artifacts != nil || p.Paths != nil || p.Risk != nil || p.Steps != nil || p.WorkingMemory != nil) && t.Assignee != actor &&
		!c.isOperatorActor(ctx, tx, actor) {
		if t.Assignee == "" {
			return nil, model.Keyf(model.CodeNotAssignee,
				"artifacts, paths, risk, steps and working memory are settable only by the assignee; the task is unclaimed", key)
		}
		return nil, model.Keyf(model.CodeNotAssignee,
			"artifacts, paths, risk, steps and working memory are settable only by the assignee ("+t.Assignee+")", key)
	}

	textAmended := p.Title != nil || p.Description != nil
	fieldsChanged := p.Priority != nil || p.Reviewer != nil || p.Labels != nil || p.Paths != nil || p.Artifacts != nil || p.Due != nil || p.Risk != nil || p.Steps != nil || p.WorkingMemory != nil || textAmended

	// 1. Fields first (cheap, no law involved).
	if fieldsChanged {
		if err := store.UpdateTaskFields(ctx, tx, t.ID, store.TaskFieldsPatch{
			Priority: p.Priority, Reviewer: p.Reviewer, Labels: p.Labels,
			Paths: p.Paths, Artifacts: p.Artifacts, Due: due,
			Title: p.Title, Description: p.Description, Risk: p.Risk,
			Steps: p.Steps, WorkingMemory: p.WorkingMemory,
			Actor: actor, Now: now,
		}); err != nil {
			return nil, model.Internalf("apply fields: %v", err)
		}
	}
	// Keep the in-memory row in sync for the transition laws below:
	// the reviewer field is applied to the row before planMove reads
	// it, so a patch that clears the reviewer while ENTERING review
	// hits the entry law against the cleared state (not the stale
	// one) — the reflex then decides the outcome.
	if p.Reviewer != nil {
		t.Reviewer = *p.Reviewer
	}
	// The reviewer clear IN the review role (LIA-441): the row must
	// not be left stranded — the board re-names the reviewer with the
	// reflex (the board actor, its own task-patched event). No
	// candidate: the row sits — today's behavior (the ping stays
	// suppressed, a human can still name one with the shared token).
	// A status change in the same patch is planMove's reflex to
	// handle (the entry law), so this runs on field-only clears.
	if p.Reviewer != nil && *p.Reviewer == "" && p.Status == "" {
		if st, ok := wf.Status(t.Status); ok && st.Role == model.RoleReview {
			if _, seq, err := c.applyReviewReflex(ctx, tx, b, t, wf, now); err != nil {
				return nil, err
			} else if seq > 0 {
				*seqs = append(*seqs, seq)
			}
		}
	}
	// 2. Status, if requested: the transition law, including reflexes
	// when the task lands in an end role.
	statusChanged := false
	if p.Status != "" {
		pm, err := c.planMove(ctx, tx, t, wf, p.Status, p.Note, actor, now, moveOpts{})
		if err != nil {
			return nil, err
		}
		seq, err := c.applyMoveTx(ctx, tx, b, t, pm, now)
		if err != nil {
			return nil, err
		}
		if seq > 0 {
			*seqs = append(*seqs, seq)
		}
		statusChanged = pm.patch.Status != t.Status
		if statusChanged {
			if toSt, _ := wf.Status(pm.patch.Status); toSt.Role == model.RoleEnd {
				rseqs, err := c.reflexesTx(ctx, tx, b, wf, t, now)
				if err != nil {
					return nil, err
				}
				*seqs = append(*seqs, rseqs...)
			}
		}
	}
	if !statusChanged && !fieldsChanged {
		return nil, model.BadRequest("empty patch: nothing to change")
	}
	// 3. Fields-only patch: its own event (a status change already
	// recorded a task-moved event with the fields in its payload).
	if !statusChanged {
		data := map[string]any{}
		if p.Priority != nil {
			data["priority"] = *p.Priority
		}
		if p.Reviewer != nil {
			data["reviewer"] = *p.Reviewer
		}
		if p.Labels != nil {
			data["labels"] = *p.Labels
		}
		if p.Paths != nil {
			data["paths"] = *p.Paths
		}
		if p.Artifacts != nil {
			data["artifacts"] = *p.Artifacts
		}
		if p.Due != nil {
			data["due"] = *p.Due
		}
		if p.Risk != nil {
			data["risk"] = *p.Risk
		}
		if p.Steps != nil {
			data["steps"] = *p.Steps
		}
		if p.WorkingMemory != nil {
			data["working_memory"] = *p.WorkingMemory
		}
		if len(data) > 0 {
			// appendEventTx marshals the payload itself; pass the map.
			seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventTaskPatched), actor,
				map[string]any{"fields": data}, now)
			if err != nil {
				return nil, err
			}
			*seqs = append(*seqs, seq)
		}
	}
	// The text amend (M13, LIA-345): its own event kind — one event per
	// amend patch, data = the fields changed (names only; the row
	// carries the truth). Written beside the status event when a
	// patch amends and moves at once (the audit log is
	// reconstructable).
	if textAmended {
		var fields []string
		if p.Title != nil {
			fields = append(fields, "title")
		}
		if p.Description != nil {
			fields = append(fields, "description")
		}
		seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventTaskAmended), actor,
			map[string]any{"fields": fields}, now)
		if err != nil {
			return nil, err
		}
		*seqs = append(*seqs, seq)
	}
	fresh, err := store.GetTaskByBoardKey(ctx, tx, board, key)
	if err != nil || fresh == nil {
		return nil, model.Internalf("reload task after patch: %v", err)
	}
	return c.taskToModel(ctx, tx, fresh)
}
