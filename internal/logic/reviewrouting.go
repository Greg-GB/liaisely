// SPDX-License-Identifier: AGPL-3.0-only

// reviewrouting.go — the review routing (the review-rules rollout, R2;
// LIA-725, docs/review-rules.md §2).
//
// The routing is the engine that COMPUTES each row's review class from
// observed facts, and records it through R1's decision path. The table
// is board configuration (workflow.review.routing — an ordered list of
// named conditions over a closed vocabulary; first match wins), and the
// sensitive-path list it reads is the board's own (workflow.review.
// sensitive_paths; absent = the engine constant) — one list, two
// readers: the auto-merge gate's refusal and the routing's human
// condition read the same field, so the two surfaces can never
// disagree about what is risky.
//
// The law:
//
//   - no routing, no computed class: a board whose workflow carries no
//     review.routing has no computed decision — the row's reviewer field
//     alone decides, byte-for-byte the pre-R2 world (the absence pin).
//   - the table is a closed vocabulary (model.ParseReviewCondition):
//     label:<x>, sensitive, touches:<path>, touches_core:<path>,
//     diff_over[/<n>], multi_author, owner-named, default. No
//     expression language: a new condition is a new pinned law
//     (autonomy §6 — per-board conditions are permanently off-budget).
//   - the routing evaluates at the moments the facts a condition reads
//     can change: a task created, a label/PR-artifact/reviewer change,
//     a PR fact observed (the poller's diff half), a routing or
//     bound change. It is never a poll loop — the evaluations are
//     event-driven writes.
//   - the evaluation writes through R1's RecordReviewDecision path
//     (board actor): the no-churn law stands (an identical decision
//     writes nothing — a re-evaluation on a changed trigger that
//     computes the same class+reviewer+reason+rule is silent).
//   - the reviewer the class names is set on the row (board actor,
//     one task-patched event, the reflex's shape): human names the
//     board's operator principal; agent names the existing reflex's
//     pick (a qualified live non-assignee) when the row's reviewer is
//     empty — and never overwrites a reviewer a human or agent named
//     (a named reviewer stands: a human's explicit choice outranks the
//     computed class). none clears a reviewer the BOARD set (the
//     routing releases its own gate); a reviewer a human set stays.
//   - a class that cannot be named is not recorded: agent with no
//     qualified candidate, human with no operator principal — the row
//     keeps today's behavior (no decision, the gate as-is). Recording a
//     class the board cannot staff would be a record about a world that
//     does not exist (R3's escalation is the answer to the staffing
//     gap, not a fiction).
//   - the matching law (touches / touches_core / sensitive): a
//     trailing / is a subtree prefix, else an exact file path — the
//     same law the auto-merge gate applies to the same list.
//   - the diff facts come from the PR-fact diff half (the poller's
//     observation: files, size, authors). An UNOBSERVED half does not
//     fire a diff-touching condition (the observation is the fact — no
//     condition fires on what the board has not seen).
package logic

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// RoutingFacts is the fact set one routing evaluation reads: the row's
// labels, its PR's observed diff half (nil/zero = unobserved), whether
// the owner named the row a decision, and the board's two lists
// (sensitive paths, auto-merge bound).
type RoutingFacts struct {
	Labels     []string
	Files      []string // the PR's changed files (nil = the diff half is unobserved)
	DiffFiles  int
	DiffLines  int
	Authors    []string
	OwnerNamed bool
	Sensitive  []string
	BoundFiles int
	BoundLines int
}

// pathMatch is the matching law (the gate's law, mirrored): a trailing
// / is a subtree prefix, else an exact file path.
func pathMatch(file, pattern string) bool {
	if strings.HasSuffix(pattern, "/") {
		return strings.HasPrefix(file, pattern)
	}
	return file == pattern
}

// matchesAny reports whether any file hits any pattern (the matching
// law per entry).
func matchesAny(files, patterns []string) (string, bool) {
	for _, f := range files {
		for _, p := range patterns {
			if pathMatch(f, p) {
				return f, true
			}
		}
	}
	return "", false
}

// matchCondition evaluates one named condition of the closed
// vocabulary against the fact set (a pure function — the table
// evaluation is deterministic over its inputs).
func matchCondition(kind, arg string, f RoutingFacts) bool {
	switch kind {
	case model.ReviewConditionLabel:
		return slices.Contains(f.Labels, arg)
	case model.ReviewConditionSensitive:
		if f.Files == nil {
			return false // unobserved half: no condition fires
		}
		_, hit := matchesAny(f.Files, f.Sensitive)
		return hit
	case model.ReviewConditionTouches, model.ReviewConditionTouchesCore:
		if f.Files == nil {
			return false
		}
		_, hit := matchesAny(f.Files, []string{arg})
		return hit
	case model.ReviewConditionDiffOver:
		if f.Files == nil {
			return false
		}
		if arg == "" {
			// The auto-merge bound shape: the board's effective bound
			// (board override > startup resolution > the constant).
			return f.DiffFiles > f.BoundFiles || f.DiffLines > f.BoundLines
		}
		n := 0
		fmt.Sscanf(arg, "%d", &n)
		return f.DiffFiles > n
	case model.ReviewConditionMultiAuthor:
		return len(f.Authors) > 1
	case model.ReviewConditionOwnerNamed:
		return f.OwnerNamed
	case model.ReviewConditionDefault:
		return true
	default:
		return false // unreachable: the vocabulary is validated at write
	}
}

// EvaluateRouting runs the table first-match-wins over the fact set:
// it returns the first entry whose condition matches (its class and
// the condition string as the rule name), or matched=false when no
// entry matches (a table without a default entry that matches nothing
// yields NO decision — the table said nothing, the pre-R2 world
// stands).
func EvaluateRouting(rules []model.ReviewRule, f RoutingFacts) (class, rule string, matched bool) {
	for _, r := range rules {
		kind, arg, ok := model.ParseReviewCondition(r.If)
		if !ok {
			continue // unreachable: validated at workflow write
		}
		if matchCondition(kind, arg, f) {
			return r.Class, r.If, true
		}
	}
	return "", "", false
}

// routingReason renders the decision's reason: a pure function of the
// rule and the facts that fired it (stable across re-evaluations — the
// no-churn law depends on it: the same facts render the same reason, so
// a re-evaluation on a changed trigger computes an identical decision
// and writes nothing).
func routingReason(rule string, f RoutingFacts) string {
	kind, arg, _ := model.ParseReviewCondition(rule)
	switch kind {
	case model.ReviewConditionLabel:
		return "the row carries the label " + arg
	case model.ReviewConditionSensitive:
		if file, hit := matchesAny(f.Files, f.Sensitive); hit {
			return "the PR touches a sensitive path: " + file
		}
		return "the PR touches a sensitive path"
	case model.ReviewConditionTouches, model.ReviewConditionTouchesCore:
		if file, hit := matchesAny(f.Files, []string{arg}); hit {
			return "the PR touches " + arg + " (" + file + ")"
		}
		return "the PR touches " + arg
	case model.ReviewConditionDiffOver:
		if arg == "" {
			return fmt.Sprintf("the PR's diff exceeds the auto-merge bound (%d files / %d lines against %d / %d)",
				f.DiffFiles, f.DiffLines, f.BoundFiles, f.BoundLines)
		}
		return fmt.Sprintf("the PR's diff exceeds %s files (%d changed)", arg, f.DiffFiles)
	case model.ReviewConditionMultiAuthor:
		return fmt.Sprintf("the PR has commits by %d authors", len(f.Authors))
	case model.ReviewConditionOwnerNamed:
		return "the owner named the row a decision (set its reviewer)"
	case model.ReviewConditionDefault:
		return "no rule matched (the table's default)"
	}
	return "the rule " + rule + " matched"
}

// reevaluateRouting evaluates the board's routing table for ONE task
// and writes the outcome: the row's reviewer adjustment (board actor)
// and the R1 decision record. It is the event-driven evaluation — the
// callers are the moments the facts can change (create, label/PR/
// reviewer patch, a PR fact observed, a routing/bound change). A board
// with no routing table is a no-op (the absence pin: byte-for-byte
// today). Errors are returned to the caller (the triggering mutation
// stands — a routing failure never fails the work it observes; the
// next evaluation retries).
func (c *Core) reevaluateRouting(ctx context.Context, board, key, trigger string) error {
	b, wf, t, err := c.loadRoutingContext(ctx, board, key)
	if err != nil {
		return err
	}
	if b == nil || t == nil {
		return nil // no board, no row, or a terminal row: nothing to evaluate
	}
	if len(wf.Review.Routing) == 0 {
		return nil // no routing = no computed class = the pre-R2 world
	}
	f, err := c.routingFacts(ctx, b, t, wf)
	if err != nil {
		return err
	}
	class, rule, matched := EvaluateRouting(wf.Review.Routing, f)
	if !matched {
		return nil // the table said nothing: no decision, today's law
	}
	// The reviewer the class names (a class that cannot be named is
	// not recorded — see the file comment's staffing law).
	reviewer, ok := c.routingReviewer(ctx, b, t, class, f, wf)
	if !ok {
		// The staffing law's clearance: a computed class the board
		// cannot staff is not recorded — and a previously recorded
		// decision CANNOT stand: it would claim a class the facts no
		// longer support (the row's facts escalated past the roster's
		// staffing). Clear it: the row falls back to the uncomputed
		// behavior (the gate as-is), and R3's escalation is the answer
		// to the staffing gap, not a stale record.
		if t.ReviewDecisionJSON != nil {
			return c.ClearReviewDecision(ctx, board, key, boardActor)
		}
		return nil
	}
	// The row's reviewer adjustment (board actor): set the class's
	// named reviewer; for none, clear a reviewer the board itself set
	// (a human-named reviewer always stands).
	desired := t.Reviewer
	switch class {
	case model.ReviewClassNone:
		if t.Reviewer != "" && c.lastReviewerSetByBoard(ctx, t) {
			desired = ""
		}
	case model.ReviewClassAgent, model.ReviewClassHuman:
		desired = reviewer
	}
	if desired != t.Reviewer {
		if err := c.setRoutingReviewerTx(ctx, b, t, desired); err != nil {
			return err
		}
	}
	return c.RecordReviewDecision(ctx, board, key, model.ReviewDecision{
		Class:    class,
		Reviewer: reviewer,
		Reason:   routingReason(rule, f),
		Rule:     rule,
	}, boardActor)
}

// reevaluateBoardRouting re-evaluates every non-terminal row of the
// board (a routing change is a decision change for all of them — the
// churn is real, it is the re-derivation; the no-churn law keeps the
// rows whose answer did not move silent).
func (c *Core) reevaluateBoardRouting(ctx context.Context, board, trigger string) error {
	b, wf, err := c.boardAndWorkflow(ctx, c.db, board)
	if err != nil {
		return err
	}
	if b == nil || len(wf.Review.Routing) == 0 {
		return nil
	}
	rows, err := store.ListSnapshot(ctx, c.db, board, store.TaskFilter{})
	if err != nil {
		return model.Internalf("list board tasks: %v", err)
	}
	for _, t := range rows {
		if st, ok := wf.Status(t.Status); ok && st.Role == model.RoleEnd {
			continue // a terminal row carries no decision
		}
		if err := c.reevaluateRouting(ctx, board, t.Key, trigger); err != nil {
			return err
		}
	}
	return nil
}

// loadRoutingContext loads the board, workflow, and task for one
// evaluation: terminal rows (and missing rows/boards) come back as
// no-ops (t == nil), so the caller needs no status logic of its own.
func (c *Core) loadRoutingContext(ctx context.Context, board, key string) (*store.BoardRow, *model.Workflow, *store.TaskRow, error) {
	b, wf, err := c.boardAndWorkflow(ctx, c.db, board)
	if err != nil {
		return nil, nil, nil, err
	}
	if b == nil {
		return nil, nil, nil, nil
	}
	t, err := store.GetTaskByBoardKey(ctx, c.db, board, key)
	if err != nil {
		return nil, nil, nil, model.Internalf("load task: %v", err)
	}
	if t == nil {
		return b, wf, nil, nil
	}
	if st, ok := wf.Status(t.Status); ok && st.Role == model.RoleEnd {
		return b, wf, nil, nil // terminal: the gate is gone, no decision
	}
	return b, wf, t, nil
}

// routingFacts assembles the fact set for one evaluation: the row's
// labels, its PR's observed diff half (the task's kind="pr" artifact
// joined to the pr-facts row; no artifact or unobserved half = nil
// files), the owner-naming, and the board's two lists.
func (c *Core) routingFacts(ctx context.Context, b *store.BoardRow, t *store.TaskRow, wf *model.Workflow) (RoutingFacts, error) {
	f := RoutingFacts{Labels: t.Labels}
	// The board's sensitive list: the board field, else the engine
	// constant — one list, two readers (the gate reads the same).
	f.Sensitive = wf.Review.SensitivePaths
	if len(f.Sensitive) == 0 {
		f.Sensitive = model.SensitivePathsDefault
	}
	// The board's effective auto-merge bound: board override >
	// startup resolution (the serve config) > the documented constant
	// (the same precedence the diff-bound gate resolves).
	f.BoundFiles, f.BoundLines = c.autoMergeBaseBounds()
	if b.AutoMergeMaxFiles > 0 {
		f.BoundFiles = int(b.AutoMergeMaxFiles)
	}
	if b.AutoMergeMaxLines > 0 {
		f.BoundLines = int(b.AutoMergeMaxLines)
	}
	// The PR's diff half: the task's kind="pr" artifact's observed
	// facts. No artifact (pure board work) = no PR facts (the label
	// conditions and the default only — the design's own law).
	for _, a := range t.Artifacts {
		if a.Kind != "pr" {
			continue
		}
		fact, err := store.GetPRFact(ctx, c.db, b.Key, t.Key, a.Ref)
		if err != nil {
			return f, model.Internalf("pr fact %s: %v", a.Ref, err)
		}
		if fact == nil {
			return f, nil // the PR is unobserved: no diff facts
		}
		if fact.FilesJSON != "" {
			var files []string
			if err := json.Unmarshal([]byte(fact.FilesJSON), &files); err != nil {
				return f, model.Internalf("pr fact %s files: %v", a.Ref, err)
			}
			f.Files = files
			f.DiffFiles = fact.DiffFiles
			f.DiffLines = fact.DiffLines
		}
		if fact.AuthorsJSON != "" {
			var authors []string
			if err := json.Unmarshal([]byte(fact.AuthorsJSON), &authors); err != nil {
				return f, model.Internalf("pr fact %s authors: %v", a.Ref, err)
			}
			f.Authors = authors
		}
		return f, nil // one PR artifact is the row's PR (the first wins)
	}
	// The owner-naming: the row's reviewer was last set by an
	// operator-class actor (the owner named it a decision row).
	f.OwnerNamed = t.Reviewer != "" && c.lastReviewerIsOperator(ctx, t)
	return f, nil
}

// lastReviewerIsOperator reports whether the row's reviewer was most
// recently SET (a non-empty value written) by an operator-class actor
// (the owner's naming). The scan is over the task's own event log (the
// durable record of who wrote the field): the most recent
// task-created/task-patched event carrying a non-empty reviewer write,
// and that event's actor's principal class. A clear (an empty write)
// is not a set — the scan passes over it to the previous set.
func (c *Core) lastReviewerIsOperator(ctx context.Context, t *store.TaskRow) bool {
	return c.lastReviewerClass(ctx, t) == string(model.AgentKindOperator)
}

// lastReviewerSetByBoard reports whether the row's reviewer was most
// recently set by the board (the board actor — the reflex or the
// routing's own write): the routing may clear a reviewer it set, but
// never a reviewer a human or agent named.
func (c *Core) lastReviewerSetByBoard(ctx context.Context, t *store.TaskRow) bool {
	return c.lastReviewerClass(ctx, t) == boardActor
}

// lastReviewerClass resolves the principal class of the row's
// reviewer's most recent setter ("" when the log names no setter —
// a pre-log row: treated as not-board, the conservative side).
func (c *Core) lastReviewerClass(ctx context.Context, t *store.TaskRow) string {
	events, err := store.EventsForTask(ctx, c.db, t.ID, 200)
	if err != nil {
		return ""
	}
	for _, e := range events { // seq DESC: the most recent set first
		if e.Kind != string(model.EventTaskCreated) && e.Kind != string(model.EventTaskPatched) {
			continue
		}
		var payload struct {
			Reviewer string         `json:"reviewer"`
			Fields   map[string]any `json:"fields"`
		}
		if err := json.Unmarshal([]byte(e.DataJSON), &payload); err != nil {
			continue
		}
		v := payload.Reviewer
		if raw, ok := payload.Fields["reviewer"]; ok {
			if s, ok := raw.(string); ok {
				v = s
			}
		}
		if v == "" {
			continue // a clear (or no reviewer in this event): not a set
		}
		if e.Actor == boardActor {
			return boardActor
		}
		a, err := store.GetAgent(ctx, c.db, e.Actor)
		if err != nil || a == nil {
			return "" // a ghost setter: the conservative side (not board)
		}
		return a.Kind
	}
	return ""
}

// routingReviewer names the reviewer a computed class requires, or
// ok=false when the class cannot be staffed (agent with no qualified
// candidate; human with no operator principal) — the staffing law: an
// unstaffable class is not recorded. A row that already carries a
// non-empty reviewer keeps it for the agent class (a named reviewer
// stands); the human class always names the operator principal (that
// IS the human decision — a row whose reviewer is the owner is the
// human-class shape).
func (c *Core) routingReviewer(ctx context.Context, b *store.BoardRow, t *store.TaskRow, class string, f RoutingFacts, wf *model.Workflow) (string, bool) {
	switch class {
	case model.ReviewClassNone:
		return "", true
	case model.ReviewClassAgent:
		if t.Reviewer != "" {
			return t.Reviewer, true // a named reviewer stands
		}
		pick, err := c.pickRoutingReflex(ctx, b, t, wf)
		if err != nil {
			return "", false
		}
		return pick, pick != ""
	case model.ReviewClassHuman:
		op, err := c.operatorPrincipal(ctx, b)
		if err != nil {
			return "", false
		}
		return op, op != ""
	}
	return "", false
}

// pickRoutingReflex is the agent class's pick: the existing
// deterministic review reflex (a live, idle, non-assignee agent with
// the reviewer role; name order) — R2 reuses the reflex as-is; R3
// generalizes it. The workflow carries the active status (the reflex
// reads the active-role rows for the idle check).
func (c *Core) pickRoutingReflex(ctx context.Context, b *store.BoardRow, t *store.TaskRow, wf *model.Workflow) (string, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return "", model.Internalf("begin routing reflex: %v", err)
	}
	defer tx.Rollback()
	// The pick is a pure read (the reflex's own write path,
	// applyReviewReflex, is the row's normal gate entry; here the
	// routing only needs the pick to name the record).
	pick, err := c.pickReviewReflex(ctx, tx, b.Key, wf.Claim.To, t.Assignee, t.CreatedBy, c.clock.Now())
	if err != nil {
		return "", err
	}
	return pick, tx.Rollback()
}

// operatorPrincipal names the board's operator principal: the
// operator-kind agent, name order (deterministic — the roster's
// own order), "" when the board has none (a board without an operator
// cannot staff the human class — the staffing law).
func (c *Core) operatorPrincipal(ctx context.Context, b *store.BoardRow) (string, error) {
	touches, err := store.ListBoardAgents(ctx, c.db, b.Key)
	if err != nil {
		return "", model.Internalf("list board agents: %v", err)
	}
	names := make([]string, 0, len(touches))
	for _, r := range touches {
		a, err := store.GetAgent(ctx, c.db, r.Name)
		if err != nil {
			return "", model.Internalf("load agent %s: %v", r.Name, err)
		}
		if a != nil && a.Kind == string(model.AgentKindOperator) {
			names = append(names, r.Name)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "", nil
	}
	return names[0], nil
}

// setRoutingReviewerTx writes the routing's reviewer adjustment on the
// row (board actor, one task-patched event — the reflex's shape): the
// field write plus the event, in the caller's flow. The caller
// publishes (the event seq is collected here and returned through the
// publish at the caller's commit boundary — here it is its own
// transaction, so it publishes itself).
func (c *Core) setRoutingReviewerTx(ctx context.Context, b *store.BoardRow, t *store.TaskRow, reviewer string) error {
	var seqs []int64
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		r := reviewer
		if err := store.UpdateTaskFields(ctx, tx, t.ID, store.TaskFieldsPatch{Reviewer: &r}); err != nil {
			return model.Internalf("routing reviewer: set: %v", err)
		}
		seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventTaskPatched),
			boardActor, map[string]any{"reviewer": reviewer, "reflex": "routing"}, c.clock.Now())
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

// autoMergeBaseBounds is the startup resolution of the diff bound
// (the serve config; the documented constant when unset) — the base
// of the board > startup > constant precedence the routing's
// diff_over condition resolves, the same precedence the gate does.
func (c *Core) autoMergeBaseBounds() (int, int) {
	if c.autoMergeBaseFiles > 0 {
		return c.autoMergeBaseFiles, c.autoMergeBaseLines
	}
	return model.MaxAutoChangedFiles, model.MaxAutoDiffLines
}
