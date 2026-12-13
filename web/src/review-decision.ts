// review-decision.ts — the card's decision line (the review-rules
// rollout, R1; LIA-724, docs/review-rules.md; the LIA-863
// declutter): a row's declared review decision as a one-line reading
// (the class, the named approver, the reason) with the tooltip
// carrying the rule that fired and the setter. Pure: the same row
// renders the same line (the test pin's target). Null in TWO cases:
// a row with no recorded decision (the pre-routing world: no line, no
// tooltip), and a none-class decision — the routing default on every
// row of a routed board: no gate, so no line. The card shows the
// decision only when a gate exists (agent or human); the detail
// overlay reads the record straight off the task and keeps the full
// text.
import type { Task } from "./api.js";

export function reviewDecision(
  t: Task,
): { line: string; tip: string } | null {
  const rd = t.review_decision;
  if (!rd) return null;
  // No gate, no line (LIA-863): class none means the board recorded
  // that no review is required — rendering it on every card is noise
  // that drowns the agent/human cases that carry a named approver.
  if (rd.class === "none") return null;
  const line =
    "review: " + rd.class + (rd.reviewer ? " (" + rd.reviewer + ")" : "") + " — " + rd.reason;
  const tip = [
    rd.rule ? "rule: " + rd.rule : "",
    "by " + rd.decided_by + " @ " + rd.decided_at,
  ]
    .filter(Boolean)
    .join(" · ");
  return { line, tip };
}
