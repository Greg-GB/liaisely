/**
 * The decision-line pin (the review-rules rollout, R1; LIA-724,
 * docs/review-rules.md; the LIA-863 declutter): the card
 * renders a row's declared review decision as a one-line reading —
 * the class, the named approver, the reason — with the tooltip
 * carrying the rule that fired and the setter. The card shows the
 * decision ONLY when a gate exists: a none-class decision (the
 * routing default on a routed board) renders nothing, so the line
 * never becomes noise. Pure, pinned on the EMITTED dist/ (npm run
 * build first), like the other module pins:
 *
 * - an agent-class decision renders the reviewer in parens;
 * - a human-class decision names the operator principal;
 * - a none-class decision renders NOTHING (no gate, no line — the
 *   detail overlay keeps the full record);
 * - the tooltip carries the rule (when present) and the setter;
 * - a row with no recorded decision renders nothing (null — the
 *   pre-routing world: no line, no tooltip).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { reviewDecision } from "../dist/review-decision.js";
import type { Task } from "../src/api.ts";

const base: Task = {
  id: 1,
  key: "T-1",
  board: "t",
  title: "the row",
  description: "",
  status: "in_progress",
  priority: 2,
  assignee: "pi",
  reviewer: "",
  labels: [],
  parent: null,
  blocked_by: [],
  claim_expires_at: null,
  created_by: "pi",
  updated_by: "pi",
  created_at: "2026-12-05T00:00:00Z",
  updated_at: "2026-12-05T00:00:00Z",
  version: 1,
};

test("an agent-class decision renders the reviewer and the reason", () => {
  const t: Task = {
    ...base,
    review_decision: {
      class: "agent",
      reviewer: "opencode",
      reason: "the diff touches the engine core",
      rule: "engine-core",
      decided_at: "2026-12-05T01:00:00Z",
      decided_by: "board",
    },
  };
  const d = reviewDecision(t);
  assert.ok(d, "the agent-class row carries a line");
  assert.equal(
    d!.line,
    "review: agent (opencode) — the diff touches the engine core",
  );
  assert.equal(
    d!.tip,
    "rule: engine-core · by board @ 2026-12-05T01:00:00Z",
  );
});

test("a human-class decision names the operator principal", () => {
  const t: Task = {
    ...base,
    review_decision: {
      class: "human",
      reviewer: "owner",
      reason: "sensitive path: the gate definitions",
      decided_at: "2026-12-05T01:00:00Z",
      decided_by: "owner",
    },
  };
  const d = reviewDecision(t);
  assert.ok(d);
  assert.equal(
    d!.line,
    "review: human (owner) — sensitive path: the gate definitions",
  );
  assert.equal(d!.tip, "by owner @ 2026-12-05T01:00:00Z");
});

test("a none-class decision renders nothing (no gate, no line — LIA-863)", () => {
  const t: Task = {
    ...base,
    review_decision: {
      class: "none",
      reason: "docs-only diff, no gate touch",
      rule: "no-review",
      decided_at: "2026-12-05T01:00:00Z",
      decided_by: "board",
    },
  };
  // The routing default on a routed board: class none means no review
  // is required, so the card carries no line — the signal cases above
  // (agent, human) are not drowned in noise. The detail overlay reads
  // the record straight off the task and keeps the full text.
  assert.equal(reviewDecision(t), null);
});

test("a row with no recorded decision renders nothing", () => {
  assert.equal(reviewDecision({ ...base }), null);
});
