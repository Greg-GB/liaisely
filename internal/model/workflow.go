// SPDX-License-Identifier: AGPL-3.0-only

package model

import (
	"fmt"
	"regexp"
	"strings"
)

// Status returns the status with the given key.
func (w *Workflow) Status(key string) (Status, bool) {
	for _, s := range w.Statuses {
		if s.Key == key {
			return s, true
		}
	}
	return Status{}, false
}

// StatusRoles maps each status key to its engine role — the inverse of
// ByRole: the decision law's lookup (docs/dispatcher-engagement.md §3:
// rule 2 reads the review role, rule 4 the end role — by role, never by
// status key, so a custom workflow's keys survive).
func (w *Workflow) StatusRoles() map[string]Role {
	m := make(map[string]Role, len(w.Statuses))
	for _, s := range w.Statuses {
		m[s.Key] = s.Role
	}
	return m
}

// ByRole returns the (unique) status carrying the given role.
func (w *Workflow) ByRole(r Role) (Status, bool) {
	for _, s := range w.Statuses {
		if s.Role == r {
			return s, true
		}
	}
	return Status{}, false
}

// PrimaryEnd returns the workflow's "completion" status: the end-role status
// that requires an evidence note, else the first end-role status. This is
// where done/approve/rollup land; cancelled is a separate terminal path.
func (w *Workflow) PrimaryEnd() (Status, error) {
	var first Status
	haveFirst := false
	for _, s := range w.Statuses {
		if s.Role != RoleEnd {
			continue
		}
		if !haveFirst {
			first, haveFirst = s, true
		}
		if s.RequiresNote {
			return s, nil
		}
	}
	if !haveFirst {
		return Status{}, fmt.Errorf("workflow has no end-role status")
	}
	return first, nil
}

// ValidateWorkflow checks structural invariants of a workflow definition.
// Returns a canonical WORKFLOW_INVALID error when invalid, nil when OK.
//
// Rules:
//   - at least one status; status keys unique; roles unique
//   - exactly one status each of the start, ready, active roles; at least
//     one end-role status (review and blocked are optional)
//   - claim.from must be THE ready status, claim.to the active one, and
//     ttl_min within 1..1440
//   - review.gated_by must be "none" or "reviewer"
//   - requires_note is only meaningful on end-role statuses
//   - gate is only allowed on end-role statuses, and when present its cmd
//     is an absolute path with no whitespace, each argv element ≤1024
//     (docs/engine-law.md §3)
func ValidateWorkflow(w *Workflow) *Error {
	if len(w.Statuses) == 0 {
		return Keyf(CodeWorkflowInvalid, "workflow has no statuses", "")
	}
	seenKey := map[string]bool{}
	seenRole := map[Role]bool{}
	for _, s := range w.Statuses {
		if s.Key == "" {
			return Keyf(CodeWorkflowInvalid, "status with empty key", "")
		}
		if seenKey[s.Key] {
			return Keyf(CodeWorkflowInvalid, "duplicate status key "+s.Key, "")
		}
		seenKey[s.Key] = true
		// Uniqueness applies to the single-slot roles only. The end role is
		// multi-slot by design: done and cancelled are both terminal.
		if s.Role != RoleEnd && seenRole[s.Role] {
			return Keyf(CodeWorkflowInvalid, "duplicate role "+string(s.Role), "")
		}
		seenRole[s.Role] = true
		switch s.Role {
		case RoleStart, RoleReady, RoleActive, RoleReview, RoleEnd, RoleBlocked:
		default:
			return Keyf(CodeWorkflowInvalid, "unknown role "+string(s.Role), "")
		}
		if s.RequiresNote && s.Role != RoleEnd {
			return Keyf(CodeWorkflowInvalid, "requires_note only allowed on end-role status "+s.Key, "")
		}
		if s.RequiresArtifact && s.Role != RoleEnd {
			return Keyf(CodeWorkflowInvalid, "requires_artifact only allowed on end-role status "+s.Key, "")
		}
		if err := validateGate(s); err != nil {
			return err
		}
	}
	for _, r := range []Role{RoleStart, RoleReady, RoleActive} {
		if !seenRole[r] {
			return Keyf(CodeWorkflowInvalid, "workflow missing role "+string(r), "")
		}
	}
	if !seenRole[RoleEnd] {
		return Keyf(CodeWorkflowInvalid, "workflow missing end role", "")
	}
	from, ok := w.Status(w.Claim.From)
	if !ok || from.Role != RoleReady {
		return Keyf(CodeWorkflowInvalid, "claim.from must be the ready-role status", "")
	}
	to, ok := w.Status(w.Claim.To)
	if !ok || to.Role != RoleActive {
		return Keyf(CodeWorkflowInvalid, "claim.to must be the active-role status", "")
	}
	if w.Claim.TTLMin < 1 || w.Claim.TTLMin > 1440 {
		return Keyf(CodeWorkflowInvalid, "claim.ttl_min must be 1..1440", "")
	}
	if w.Claim.MaxHeld != 0 && (w.Claim.MaxHeld < 1 || w.Claim.MaxHeld > 100) {
		return Keyf(CodeWorkflowInvalid, "claim.max_held must be 1..100 (absent = default 1)", "")
	}
	if w.Claim.MaxAttempts < 0 {
		return Keyf(CodeWorkflowInvalid, "claim.max_attempts must be >= 0 (absent/0 = off)", "")
	}
	if w.Review.GatedBy != "none" && w.Review.GatedBy != "reviewer" {
		return Keyf(CodeWorkflowInvalid, `review.gated_by must be "none" or "reviewer"`, "")
	}
	// Attention thresholds: zero = engine default, otherwise a positive
	// minute count (absurdly large values would disable the sweep silently).
	const maxStaleMin = 525600 // a year
	if w.Attention.ActiveStaleMin != 0 && (w.Attention.ActiveStaleMin < 1 || w.Attention.ActiveStaleMin > maxStaleMin) {
		return Keyf(CodeWorkflowInvalid, "attention.active_stale_min must be 1..525600 (absent = default)", "")
	}
	if w.Attention.BlockedStaleMin != 0 && (w.Attention.BlockedStaleMin < 1 || w.Attention.BlockedStaleMin > maxStaleMin) {
		return Keyf(CodeWorkflowInvalid, "attention.blocked_stale_min must be 1..525600 (absent = default)", "")
	}
	if w.Attention.ReviewStaleMin != 0 && (w.Attention.ReviewStaleMin < 1 || w.Attention.ReviewStaleMin > maxStaleMin) {
		return Keyf(CodeWorkflowInvalid, "attention.review_stale_min must be 1..525600 (absent = default)", "")
	}
	if w.Attention.ReviewUnclaimedMin != 0 && (w.Attention.ReviewUnclaimedMin < 1 || w.Attention.ReviewUnclaimedMin > maxStaleMin) {
		return Keyf(CodeWorkflowInvalid, "attention.review_unclaimed_min must be 1..525600 (absent = default)", "")
	}
	// The reviewer-stale window is opt-in (0/absent = OFF), in DAYS:
	// 1..365 when set (a year — the minute fields' maxStaleMin bound).
	if w.Attention.ReviewerStaleDays < 0 || w.Attention.ReviewerStaleDays > 365 {
		return Keyf(CodeWorkflowInvalid, "attention.reviewer_stale_days must be 0 (off) or 1..365 (absent = off)", "")
	}
	// The due-overdue mark (M13, LIA-350) is the second opt-in on this
	// struct: a BOOL (attention.due_overdue, absent/false = OFF) — a
	// bool has no range to check.
	// The cost bound (LIA-445) is the third opt-in: 0/absent = OFF,
	// otherwise a positive value in the board's reporting unit (a
	// negative bound is refused; the 1e9 cap keeps an absurd value
	// from disabling the mark silently, like maxStaleMin).
	if w.Attention.CostBound < 0 || w.Attention.CostBound > 1e9 {
		return Keyf(CodeWorkflowInvalid, "attention.cost_bound must be 0 (off) or 0..1e9 (absent = off)", "")
	}
	// The auto-merge settings (M13, LIA-368 + LIA-968): proof is the
	// closed vocabulary — absent (the bar, today's law), "bar" or
	// "relaxed"; enabled is a bool — absent = inherit the server
	// posture, false = per-board off (a JSON bool has no range to
	// check; the type is enforced at unmarshal).
	switch w.AutoMerge.Proof {
	case "", AutoMergeProofBar, AutoMergeProofRelaxed:
	default:
		return Keyf(CodeWorkflowInvalid, "auto_merge.proof must be absent, \"bar\" or \"relaxed\"", "")
	}
	// The review decision table (R2, docs/review-rules.md §2):
	// each entry's condition must be in the closed vocabulary (the
	// table is configuration, not an expression language) and its class
	// in the closed class set; the default entry (the fallthrough) is
	// at most one and must be LAST (a default earlier in the table
	// would shadow every rule after it — first match wins).
	for i, r := range w.Review.Routing {
		if _, _, ok := ParseReviewCondition(r.If); !ok {
			return Keyf(CodeWorkflowInvalid, fmt.Sprintf("review.routing[%d].if is not a named condition of the closed vocabulary: %s", i, r.If), "")
		}
		if r.Class != ReviewClassNone && r.Class != ReviewClassAgent && r.Class != ReviewClassHuman {
			return Keyf(CodeWorkflowInvalid, fmt.Sprintf("review.routing[%d].class must be \"none\", \"agent\" or \"human\" (got %s)", i, r.Class), "")
		}
	}
	for i, r := range w.Review.Routing {
		if r.If != "default" {
			continue
		}
		if i != len(w.Review.Routing)-1 {
			return Keyf(CodeWorkflowInvalid, "review.routing: the default entry must be last (first match wins)", "")
		}
	}
	for i, p := range w.Review.SensitivePaths {
		if p == "" {
			return Keyf(CodeWorkflowInvalid, fmt.Sprintf("review.sensitive_paths[%d] is empty", i), "")
		}
	}
	return nil
}

// ValidateWorkflowChange checks that a workflow change is safe: the new
// workflow must validate, and every status key currently in use by a task
// must survive with the SAME role (removing or re-rolling a live status
// would strand or misclassify existing tasks). inUse maps live status key to
// its current role.
func ValidateWorkflowChange(old, next *Workflow, inUse map[string]Role) *Error {
	if err := ValidateWorkflow(next); err != nil {
		return err
	}
	for key, role := range inUse {
		ns, ok := next.Status(key)
		if !ok {
			return Keyf(CodeWorkflowInvalid, "status in use cannot be removed: "+key, "")
		}
		if ns.Role != role {
			return Keyf(CodeWorkflowInvalid, "status in use cannot change role: "+key, "")
		}
	}
	return nil
}

// envNameRe — an environment variable name: the identifier law (letters,
// digits, underscore; not starting with a digit). docs/engine-law.md §3.
var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// maxGateEnv bounds the allowlist: a gate names a handful of variables,
// not an environment dump.
const maxGateEnv = 20

// maxGateArgvLen bounds one argv element (title-scale, not a payload).
const maxGateArgvLen = 1024

// validateGate checks the pre-end command gate law of one status
// (docs/engine-law.md §3): end-role only; cmd an absolute path
// with no whitespace; argv elements ≤1024 chars; env names matching the
// identifier law, unique, ≤20; timeout_s 1..600.
func validateGate(s Status) *Error {
	if s.Gate == nil {
		return nil
	}
	if s.Role != RoleEnd {
		return Keyf(CodeWorkflowInvalid, "gate only allowed on end-role status "+s.Key, "")
	}
	g := s.Gate
	if g.Cmd == "" {
		return Keyf(CodeWorkflowInvalid, "gate.cmd is required on status "+s.Key, "")
	}
	if !strings.HasPrefix(g.Cmd, "/") {
		return Keyf(CodeWorkflowInvalid, "gate.cmd must be an absolute path (got "+s.Key+": "+g.Cmd+")", "")
	}
	if strings.ContainsAny(g.Cmd, " 	\n\r") {
		return Keyf(CodeWorkflowInvalid, "gate.cmd must not contain whitespace (the executable is one absolute path, arguments go in argv)", "")
	}
	for i, a := range g.Argv {
		if len(a) > maxGateArgvLen {
			return Keyf(CodeWorkflowInvalid, "gate.argv["+itoa(i)+"] exceeds "+itoa(maxGateArgvLen)+" chars", "")
		}
	}
	seenEnv := map[string]bool{}
	for i, name := range g.Env {
		if !envNameRe.MatchString(name) {
			return Keyf(CodeWorkflowInvalid, "gate.env["+itoa(i)+"] is not a valid environment variable name: "+name, "")
		}
		if seenEnv[name] {
			return Keyf(CodeWorkflowInvalid, "gate.env names must be unique (duplicate "+name+")", "")
		}
		seenEnv[name] = true
	}
	if len(g.Env) > maxGateEnv {
		return Keyf(CodeWorkflowInvalid, "gate.env allows at most "+itoa(maxGateEnv)+" variables", "")
	}
	if g.TimeoutS != 0 && (g.TimeoutS < 1 || g.TimeoutS > 600) {
		return Keyf(CodeWorkflowInvalid, "gate.timeout_s must be 1..600 (absent = default "+itoa(GateTimeoutDefaultS)+")", "")
	}
	return nil
}

// itoa is a local strconv.Itoa without importing strconv in the model
// package (the message strings are the only use).
func itoa(n int) string { return fmt.Sprintf("%d", n) }

// W1Default is the default board workflow (no review gate):
// backlog → ready → in_progress → done, plus blocked / cancelled.
var W1Default = Workflow{
	Statuses: []Status{
		{Key: "backlog", Label: "Backlog", Role: RoleStart},
		{Key: "ready", Label: "Ready", Role: RoleReady},
		{Key: "in_progress", Label: "In Progress", Role: RoleActive},
		{Key: "review", Label: "Review", Role: RoleReview},
		{Key: "done", Label: "Done", Role: RoleEnd, RequiresNote: true},
		{Key: "blocked", Label: "Blocked", Role: RoleBlocked},
		{Key: "cancelled", Label: "Cancelled", Role: RoleEnd},
	},
	Claim:  ClaimConf{From: "ready", To: "in_progress", TTLMin: 30, MaxHeld: 1},
	Review: ReviewConf{GatedBy: "none"},
}

// W2ReviewGated is the review-gated workflow: identical to W1 with
// review.gated_by = "reviewer" — direct active→done is refused when the
// task carries a reviewer; the path is active→review→approve→done.
var W2ReviewGated = Workflow{
	Statuses: []Status{
		{Key: "backlog", Label: "Backlog", Role: RoleStart},
		{Key: "ready", Label: "Ready", Role: RoleReady},
		{Key: "in_progress", Label: "In Progress", Role: RoleActive},
		{Key: "review", Label: "Review", Role: RoleReview},
		{Key: "done", Label: "Done", Role: RoleEnd, RequiresNote: true},
		{Key: "blocked", Label: "Blocked", Role: RoleBlocked},
		{Key: "cancelled", Label: "Cancelled", Role: RoleEnd},
	},
	Claim:  ClaimConf{From: "ready", To: "in_progress", TTLMin: 30, MaxHeld: 1},
	Review: ReviewConf{GatedBy: "reviewer"},
}
