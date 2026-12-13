// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// rules.go — the deterministic rule set (plan M6 §4.1): seven built-in
// rules, no LLM, no heuristics.
//
// Two triggers:
//   - event-driven (handleEvent): R1 review-requested (move into review),
//     R4 work-ready (move into ready, including the blocker-release
//     reflex), R7 task-handover (a held task handed to a named successor)
//   - aging ticks (tick): R2 review-stale, R3 review-orphaned,
//     R5 mention-unanswered, R6 claim-pre-expiry (off by default, plan
//     M8 §5 D6)
//
// The rules decide WHO and WHY; notify() decides whether the push goes
// out at all (rate caps) and records the outcome (delivery log). Every
// target set is derived from `who` liveness — the dispatcher never assumes
// an agent is awake.
package dispatcher

import (
	"fmt"
	"time"
)

// Rule ids (delivery-log "rule" column, status command, log lines).
const (
	// R1: a task entered review → ping its reviewer immediately. Removes up
	// to one poller interval of hand-off latency (MVP limitation §24.1).
	RuleReviewRequested = "review-requested"
	// R2: a task has sat in review longer than ReviewStale and its
	// reviewer is alive → re-ping the reviewer. Cooldown: CooldownStale.
	RuleReviewStale = "review-stale"
	// R3: a task has sat in review longer than ReviewStale and its
	// reviewer is NOT alive → escalate: mention every alive agent that is
	// neither the reviewer nor the assignee. Cooldown: CooldownOrphaned.
	RuleReviewOrphaned = "review-orphaned"
	// R4: a task entered ready (including the board reflex release,
	// reflex="board") and at least one agent is alive and idle → mention
	// one idle agent, round-robin. Cooldown: CooldownReady.
	RuleWorkReady = "work-ready"
	// R5: a dispatcher mention has gone unanswered (no reply comment from
	// the mentioned agent) for longer than MentionStale → re-mention, up
	// to MaxRepings times, then the mention stands (it is still on the
	// board log for the agent's next pull).
	RuleMentionUnanswered = "mention-unanswered"
	// R6 (plan M8 §5 D6): a held claim enters its warning window → one
	// attention ping to the assignee ("re-claim or finish"). Off by
	// default (PreExpiryOff); the once-per-claim law reads back the
	// claim's claim_expires_at from the delivery log (ClaimWarned).
	RulePreExpiry = "claim-pre-expiry"
	// R7 (docs/engine-features.md §3, LIA-38): a task-handover event →
	// wake the successor. Wake-only by design: the note is already on the
	// task, so no layer-1 comment is posted — the channel wake carries a
	// short body. One push per event, no cooldown; replay-safety is the
	// consume loop's cursor (the R1 pattern).
	RuleTaskHandover = "task-handover"
	// R8 (docs/github-integration.md §3, LIA-60): a pr-fact event
	// moved the task's referenced PR to merged → wake the task's
	// assignee. Wake, never auto-close: the engine never fabricates a
	// done note. One push per event, no cooldown: the event is a
	// decision, and the consume loop's cursor is the replay guard (the
	// R7 pattern).
	RulePRMerged = "pr-merged"
	// R9: a pr-fact event moved the referenced PR to closed-unmerged
	// (from != merged) → wake the assignee: the PR is gone and the row's
	// fate (re-plan, re-do, or close unshipped) is a decision only the
	// assignee can make.
	RulePRClosed = "pr-closed"
	// R10 (docs/github-integration.md, LIA-468): a pr-fact event transitioned
	// the task's PR check observation TO failed → wake the assignee: the
	// standing-bar run is red and the row will not merge until it is
	// fixed. Wake only — the agent decides what the failure means
	// (re-plan, re-do, close unshipped are all its calls). Transitions
	// to pending or success are the log's narrative (the event stands) —
	// no wake. Suppressions match R8/R9 (no assignee, row terminal).
	// One push per event: the consume loop's cursor is the replay guard
	// (the R7 pattern).
	RulePRCheckFailed = "pr-check-failed"
)

// R6 policy values (the --pre-expiry flag). Unrecognized values are not
// validated here — the CLI rejects them at the flag boundary — and an
// unrecognized value degrades to PreExpiryOff in defaults().
const (
	PreExpiryOn  = "on"  // R6 fires: one warning per claim in the window
	PreExpiryOff = "off" // R6 disabled: no warning rows at all (default)
)

// Suppression reasons (delivery-log "detail" for suppressed rows).
const (
	reasonNoReviewer  = "no_reviewer"   // R1: the task has no reviewer set
	reasonNoIdleAgent = "no_idle_agent" // R4: no agent is alive and idle
	reasonNoAgent     = "no_agent"      // R3: nobody left to escalate to
	reasonCooldown    = "cooldown"      // per-rule cooldown active
	reasonRateCapPA   = "rate_cap(per-agent)"
	reasonRateCapGL   = "rate_cap(global)"
	reasonNoChannel   = "no_channel"            // layer 2: agent has no wake channel
	reasonAnswered    = "answered"              // R5: the mention was answered
	reasonMaxReached  = "max_reached"           // R5: re-ping budget exhausted
	reasonClaimWarned = "already_warned(claim)" // R6: this claim was already warned
	reasonNoAssignee  = "no_assignee"           // R8/R9/R10: the task has no assignee to wake
	reasonRowTerminal = "row_terminal"          // R8/R9/R10: the task is in an end role — nothing left to attend to
)

// bodyFor renders the mention body for a rule fire. The shape is stable and
// machine-greppable — "[liaisely:<rule>] <task>: …" — because the body is
// also the agent's pull-side signal: an agent that misses the wake finds
// the same sentence in its task comments on the next pull. age is the
// aging value for R2/R3/R5 (R6 passes the time REMAINING on the claim);
// detail carries rule-specific data (the PR number for R8/R9); both are
// ignored by rules that do not use them.
func bodyFor(rule, task, agent string, age time.Duration, detail string) string {
	age = age.Round(time.Minute)
	switch rule {
	case RuleReviewRequested:
		return fmt.Sprintf("[liaisely:%s] %s entered review — @%s please review when ready.", rule, task, agent)
	case RuleReviewStale:
		return fmt.Sprintf("[liaisely:%s] %s has been in review for %s — @%s the review is stale, please pick it up.", rule, task, age, agent)
	case RuleReviewOrphaned:
		return fmt.Sprintf("[liaisely:%s] %s has been in review for %s and its reviewer is offline — @%s please take over the review.", rule, task, age, agent)
	case RuleWorkReady:
		return fmt.Sprintf("[liaisely:%s] %s is ready — @%s it is available to claim.", rule, task, agent)
	case RuleMentionUnanswered:
		return fmt.Sprintf("[liaisely:%s] %s — @%s your mention on this task %s is unanswered, please respond.", rule, task, agent, task)
	case RulePreExpiry:
		// age here is the time remaining on the claim (the rule passes
		// exp.Sub(now), not an age): "expires in Xm — re-claim or finish"
		// (plan M8 §5 D6).
		return fmt.Sprintf("[liaisely:%s] %s — @%s your claim expires in %s — re-claim or finish, or it lapses back to the pool.", rule, task, agent, age)
	case RulePRMerged:
		// detail: the PR number (a task may reference several PRs —
		// name which one moved).
		return fmt.Sprintf("[liaisely:%s] %s — @%s PR %s is merged — the work landed; close or re-plan the row.", rule, task, agent, detail)
	case RulePRClosed:
		return fmt.Sprintf("[liaisely:%s] %s — @%s PR %s was closed unmerged — decide the row (re-plan, re-do, or close unshipped).", rule, task, agent, detail)
	case RulePRCheckFailed:
		// detail: "the <check> check run on PR <ref>'s head" (a task may
		// reference several PRs — name which one failed, and WHICH check
		// run went red).
		return fmt.Sprintf("[liaisely:%s] %s — @%s %s is FAILED — the row will not merge until the run is green.", rule, task, agent, detail)
	}
	return fmt.Sprintf("[liaisely:%s] %s — @%s", rule, task, agent)
}

// moveData extracts from/to from a task-moved event payload (the engine
// stamps {"from", "to", "note"?, "reflex"?} — logic/move.go, logic/reflex.go).
func moveData(data any) (from, to string, ok bool) {
	m, isMap := data.(map[string]any)
	if !isMap {
		return "", "", false
	}
	f, _ := m["from"].(string)
	t, _ := m["to"].(string)
	if f == "" || t == "" {
		return "", "", false
	}
	return f, t, true
}
