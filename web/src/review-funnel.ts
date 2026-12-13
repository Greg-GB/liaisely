// review-funnel.ts — the review visibility funnel (R5 of the
// review-rules rollout): the stats member's rendering — the in-review
// rows (the recorded class, the reviewer, the time in review, the
// firing attention mark) and the trailing-24h completions by path.
//
// Pure functions of the stats shape (the shapes mirror openapi.json):
// the server composes the funnel (stored decisions + the event log +
// the roster); the page renders it. Deterministic for a fixed input —
// the page shows whatever the server read, no client-side opinion.

import type {
  ReviewFunnel,
  ReviewFunnelCounts,
  ReviewFunnelRow,
} from "./api.js";

// funnelRowLine — one in-review row as a line: the key, the recorded
// class (the em dash when uncomputed — the row carries no recorded
// decision), the named reviewer, the time in review, and the firing
// mark when one stands (the "why is it stuck" one-liner: the
// escalation, the dead reviewer, the stale window).
export function funnelRowLine(r: ReviewFunnelRow, fmtHours: (h: number) => string): string {
  let s = r.key + " (" + (r.class || "—")
    + (r.reviewer ? ", " + r.reviewer : "")
    + ", " + fmtHours(r.age_h) + " in review";
  if (r.mark) s += " — " + r.mark;
  return s + ")";
}

// funnelCountsLine — the trailing-24h completions by path as a line
// (the quiet paths stay silent: a path with no completions is not
// named — the funnel says what happened, not what didn't). All-zero is
// the explicit quiet.
export function funnelCountsLine(c: ReviewFunnelCounts): string {
  const parts: string[] = [];
  if (c.auto_merged_bar) parts.push("auto(bar) " + c.auto_merged_bar);
  if (c.auto_merged_relaxed) parts.push("auto(relaxed) " + c.auto_merged_relaxed);
  if (c.agent_approved) parts.push("agent-approved " + c.agent_approved);
  if (c.human_approved) parts.push("human-approved " + c.human_approved);
  if (c.rejected) parts.push("rejected " + c.rejected);
  return "24h: " + (parts.length ? parts.join(", ") : "quiet");
}

// funnelLines — the funnel block's lines: one line per in-review row,
// then the 24h line (the counts stand alone when no row is in review).
// The order is the server's (the rows are task-key ascending).
export function funnelLines(f: ReviewFunnel, fmtHours: (h: number) => string): string[] {
  const out = f.in_review.map((r) => funnelRowLine(r, fmtHours));
  out.push(funnelCountsLine(f.last_24h));
  return out;
}
