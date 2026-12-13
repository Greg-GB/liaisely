/**
 * The review-funnel pin (the review-rules rollout, R5; LIA-729,
 * docs/review-rules.md): the stats member's rendering — the
 * in-review rows (the recorded class, the reviewer, the time in
 * review, the firing mark) and the trailing-24h completions by path.
 * Pure, pinned on the EMITTED dist/ (npm run build first), like the
 * other module pins:
 *
 * - an agent-class row renders the reviewer and the time in review;
 * - the uncomputed row renders the em dash for the class;
 * - the firing mark rides on the row (the "why is it stuck" one-liner);
 * - the 24h line names only the paths with completions (quiet stays
 *   quiet; all-zero is the explicit quiet).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import {
  funnelRowLine,
  funnelCountsLine,
  funnelLines,
} from "../dist/review-funnel.js";
import type {
  ReviewFunnel,
  ReviewFunnelCounts,
  ReviewFunnelRow,
} from "../src/api.ts";

const fmt = (h: number) => (h < 1 ? Math.round(h * 60) + "m" : Math.round(h) + "h");

const row = (over: Partial<ReviewFunnelRow> = {}): ReviewFunnelRow => ({
  key: "LIA-727",
  class: "agent",
  reviewer: "opencode",
  age_h: 26.5,
  ...over,
});

test("funnelRowLine: the class, the reviewer, the time, the mark", () => {
  assert.equal(
    funnelRowLine(row(), fmt),
    "LIA-727 (agent, opencode, 27h in review)",
  );
  // the firing mark rides on the row (the escalation's one-liner)
  assert.equal(
    funnelRowLine(row({ mark: "review-escalated: agent-class row unchanged for 2x the review-stale threshold" }), fmt),
    "LIA-727 (agent, opencode, 27h in review — review-escalated: agent-class row unchanged for 2x the review-stale threshold)",
  );
  // the uncomputed row (no recorded decision): the em dash for the class
  assert.equal(
    funnelRowLine(row({ class: "", reviewer: "" }), fmt),
    "LIA-727 (—, 27h in review)",
  );
  // the human class names its reviewer (the owner)
  assert.equal(
    funnelRowLine(row({ class: "human", reviewer: "owner" }), fmt),
    "LIA-727 (human, owner, 27h in review)",
  );
});

test("funnelCountsLine: the named paths, the explicit quiet", () => {
  const counts: ReviewFunnelCounts = {
    auto_merged_bar: 2,
    auto_merged_relaxed: 1,
    agent_approved: 3,
    human_approved: 0,
    rejected: 1,
  };
  // the quiet path (human_approved 0) is not named
  assert.equal(
    funnelCountsLine(counts),
    "24h: auto(bar) 2, auto(relaxed) 1, agent-approved 3, rejected 1",
  );
  // all-zero is the explicit quiet
  assert.equal(
    funnelCountsLine({
      auto_merged_bar: 0,
      auto_merged_relaxed: 0,
      agent_approved: 0,
      human_approved: 0,
      rejected: 0,
    }),
    "24h: quiet",
  );
});

test("funnelLines: the in-review rows, then the 24h line", () => {
  const f: ReviewFunnel = {
    in_review: [row(), row({ key: "LIA-728", class: "human", reviewer: "owner", age_h: 0.5 })],
    last_24h: {
      auto_merged_bar: 1,
      auto_merged_relaxed: 0,
      agent_approved: 0,
      human_approved: 0,
      rejected: 0,
    },
  };
  assert.deepEqual(funnelLines(f, fmt), [
    "LIA-727 (agent, opencode, 27h in review)",
    "LIA-728 (human, owner, 30m in review)",
    "24h: auto(bar) 1",
  ]);
  // no in-review rows: the counts stand alone
  assert.deepEqual(
    funnelLines({ in_review: [], last_24h: f.last_24h }, fmt),
    ["24h: auto(bar) 1"],
  );
});
