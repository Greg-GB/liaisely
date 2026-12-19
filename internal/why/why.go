// SPDX-License-Identifier: AGPL-3.0-only

// Package why is the deterministic decision-trace composer (the
// review-rules rollout, R1; LIA-724, docs/review-rules.md).
//
// The composer is a pure function: (task key, the row's current
// review decision, the row's event stream) → DecisionTrace. No LLM,
// no I/O, no clock. It answers the question the board could not
// answer before: WHY — why is this row review-gated (and why, for the
// rows that are not, why is no review required).
//
// The content law is a closed vocabulary:
//
//   - the kinds the composer admits are the decision-relevant kinds
//     (creation, decision changes, claims, handovers, PR facts, gate
//     refusals, the merge act, verdicts, terminal moves, deletion).
//     A kind outside the set is skipped — the trace is a decision
//     story, not a raw log (thread chatter is the thread's own
//     surface).
//   - a kind inside the set ALWAYS yields a summary line: a step
//     without a summary is unrepresentable (stepSummary returns ""
//     only for kinds outside the set).
//   - the order is the board's total order (seq), never the client's.
package why

import (
	"sort"

	"github.com/Greg-GB/liaisely/internal/model"
)

// Compose renders the decision trace for one row. decision is the
// row's current record (nil = none recorded — the pre-routing world);
// events is the row's event stream in any order (the composer sorts by
// the board's total order: seq, then instant, then kind — a
// deterministic tiebreak the log's gapless seq makes a formality).
func Compose(task string, decision *model.ReviewDecision, events []model.Event) *model.DecisionTrace {
	out := &model.DecisionTrace{
		Task:     task,
		Decision: decision,
		Trace:    []model.TraceStep{},
	}
	sorted := make([]model.Event, len(events))
	copy(sorted, events)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Seq != sorted[j].Seq {
			return sorted[i].Seq < sorted[j].Seq
		}
		if !sorted[i].At.Equal(sorted[j].At) {
			return sorted[i].At.Before(sorted[j].At)
		}
		return string(sorted[i].Kind) < string(sorted[j].Kind)
	})
	for _, e := range sorted {
		summary := stepSummary(e)
		if summary == "" {
			continue // outside the closed set: not part of the story
		}
		out.Trace = append(out.Trace, model.TraceStep{
			At:      e.At.Format("2006-01-02T15:04:05Z"),
			Kind:    string(e.Kind),
			Summary: summary,
		})
	}
	return out
}

// stepSummary renders one decision-relevant event as a one-line
// summary, or "" for a kind outside the closed set (skipped).
// Deterministic: the same event renders the same line.
func stepSummary(e model.Event) string {
	data, _ := e.Data.(map[string]any)
	str := func(k string) string {
		if data == nil {
			return ""
		}
		s, _ := data[k].(string)
		return s
	}
	switch e.Kind {
	case model.EventTaskCreated:
		return "created (by " + actor(e.Actor) + ")"
	case model.EventReviewDecision:
		return decisionLine(str("class"), str("reviewer"), str("reason"), str("rule"), str("decided_by"), data)
	case model.EventClaimed:
		return "claimed by " + actor(e.Actor)
	case model.EventClaimExpired:
		return "claim expired"
	case model.EventTaskHandover:
		return "handover " + str("from") + " → " + str("to")
	case model.EventPRFact:
		return "PR " + str("pr") + " " + str("state")
	case model.EventGateRefusal:
		return "auto-merge refused: " + str("reason") + prSuffix(str("pr"))
	case model.EventAutoMerge:
		return "auto-merged (PR " + str("pr") + ")"
	case model.EventAutoMergeFailed:
		return "auto-merge failed (" + str("class") + ")"
	case model.EventBuildBroken:
		return "post-merge build check: RED (" + str("pr") + ")"
	case model.EventBuildClean:
		return "post-merge build check: green (" + str("pr") + ")"
	case model.EventApproved:
		return "approved by " + actor(e.Actor)
	case model.EventRejected:
		return "rejected by " + actor(e.Actor)
	case model.EventTaskMoved:
		return "moved " + str("from") + " → " + str("to")
	case model.EventTaskDeleted:
		return "deleted"
	default:
		return ""
	}
}

// decisionLine renders one review-decision event: the class, the
// named reviewer (the agent/human classes), the reason (always — the
// transparency law), the rule that fired (when present), and the
// setter. A clear event (data "cleared": true) renders as a
// retraction.
func decisionLine(class, reviewer, reason, rule, decidedBy string, data map[string]any) string {
	if cleared, _ := data["cleared"].(bool); cleared {
		return "decision cleared (by " + actorOr(decidedBy, "board") + ")"
	}
	s := "decision: " + class
	if reviewer != "" {
		s += " (" + reviewer + ")"
	}
	s += " — " + reason
	if rule != "" {
		s += " [rule: " + rule + "]"
	}
	s += " (by " + actorOr(decidedBy, "board") + ")"
	return s
}

func actor(a string) string {
	if a == "" {
		return "board"
	}
	return a
}

func actorOr(a, fallback string) string {
	if a == "" {
		return fallback
	}
	return a
}

func prSuffix(pr string) string {
	if pr == "" {
		return ""
	}
	return " (PR " + pr + ")"
}
