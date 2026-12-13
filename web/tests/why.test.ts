/**
 * Unit tests for the progression node graph's pure helpers (the
 * review-rules rollout, R1): the event-kind → design-token
 * mapping, the kind label, the compact instant, the dwell label, the
 * trace → node composition (head de-dupe included), and the SVG builder
 * (a deterministic string — the golden-export law in miniature, the
 * rollups.ts precedent). The runtime import points at the EMITTED dist/
 * (npm run build first), like the other suites.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import {
  compactAt,
  dwellFor,
  kindLabel,
  nodeGraphSvg,
  nodesFor,
  toneFor,
} from "../dist/why.js";

// A full trace: a recorded decision (the head) plus a chronological
// chain of decision-relevant events (the composer's seq order).
const trace = {
  task: "LIA 7",
  decision: {
    class: "agent",
    reviewer: "rev",
    reason: "sensitive path",
    rule: "reflex:sensitive",
    decided_at: "2026-11-22T10:00:00Z",
    decided_by: "board",
  },
  trace: [
    { at: "2026-11-22T09:00:00Z", kind: "task-created", summary: "created (by alice)" },
    { at: "2026-11-22T09:30:00Z", kind: "claimed", summary: "claimed by bob" },
    { at: "2026-11-22T11:00:00Z", kind: "approved", summary: "approved by rev" },
  ],
};

test("toneFor: the design-token per event kind (tokens.json's roles)", () => {
  assert.equal(toneFor("task-created"), "violet");
  assert.equal(toneFor("review-decision"), "key");
  assert.equal(toneFor("claimed"), "key");
  assert.equal(toneFor("claim-expired"), "amber");
  assert.equal(toneFor("task-handover"), "pink");
  assert.equal(toneFor("pr-fact"), "cyan");
  assert.equal(toneFor("gate-refusal"), "red");
  assert.equal(toneFor("auto-merge"), "emerald");
  assert.equal(toneFor("auto-merge-failed"), "red");
  assert.equal(toneFor("approved"), "emerald");
  assert.equal(toneFor("rejected"), "red");
  assert.equal(toneFor("task-moved"), "cyan");
  assert.equal(toneFor("task-deleted"), "red");
  // an unknown kind is neutral, never a crash
  assert.equal(toneFor("something-unknown"), "faint");
});

test("kindLabel: the short tag per event kind (unknown renders as-is)", () => {
  assert.equal(kindLabel("task-created"), "created");
  assert.equal(kindLabel("review-decision"), "decision");
  assert.equal(kindLabel("task-handover"), "handover");
  assert.equal(kindLabel("pr-fact"), "PR");
  assert.equal(kindLabel("gate-refusal"), "gate refusal");
  assert.equal(kindLabel("mystery-kind"), "mystery-kind");
});

test("compactAt: the instant as a compact label (short renders as-is)", () => {
  assert.equal(compactAt("2026-11-22T14:05:30Z"), "11-22 14:05");
  assert.equal(compactAt("short"), "short");
});

test("dwellFor: the gap between two instants, human-readable", () => {
  assert.equal(dwellFor("2026-11-22T09:00:00Z", "2026-11-22T09:45:00Z"), "45m");
  assert.equal(dwellFor("2026-11-22T09:00:00Z", "2026-11-22T12:05:00Z"), "3h 05m");
  assert.equal(dwellFor("2026-11-22T09:00:00Z", "2026-11-24T14:00:00Z"), "2d 5h");
  // sub-minute is "0m" (never negative, never a fraction)
  assert.equal(dwellFor("2026-11-22T09:00:00Z", "2026-11-22T09:00:30Z"), "0m");
  // an unparseable or out-of-order pair is no label (never a crash)
  assert.equal(dwellFor("nope", "2026-11-22T09:00:00Z"), "");
  assert.equal(dwellFor("2026-11-22T10:00:00Z", "2026-11-22T09:00:00Z"), "");
  // the sub-second precision the record carries (RFC3339Nano) parses fine
  assert.equal(
    dwellFor("2026-11-22T09:00:00.123456789Z", "2026-11-22T09:30:00.987654321Z"),
    "30m",
  );
});

test("nodesFor: the decision leads as the head, the trace follows in order", () => {
  const nodes = nodesFor(trace);
  assert.equal(nodes.length, 4);
  // the head: the recorded decision
  assert.equal(nodes[0].isDecision, true);
  assert.equal(nodes[0].label, "decision");
  assert.equal(nodes[0].tone, "key");
  assert.match(nodes[0].summary, /agent \(rev\)/);
  assert.match(nodes[0].summary, /sensitive path/);
  assert.match(nodes[0].summary, /rule: reflex:sensitive/);
  // the chronological steps follow, in the composer's order
  assert.equal(nodes[1].kind, "task-created");
  assert.equal(nodes[1].isDecision, false);
  assert.equal(nodes[2].kind, "claimed");
  assert.equal(nodes[3].kind, "approved");
});

test("nodesFor: the dwell rides each node from its predecessor", () => {
  const nodes = nodesFor(trace);
  // the head (10:00) leads the chain; the first step (09:00, the
  // creation) PRECEDES the head — the head is a summary above the
  // timeline, not a point on it, so no (negative) label on that edge
  assert.equal(nodes[0].dwell, "");
  assert.equal(nodes[1].dwell, "");
  assert.equal(nodes[2].dwell, "30m"); // 09:00 -> 09:30
  assert.equal(nodes[3].dwell, "1h 30m"); // 09:30 -> 11:00
});

test("nodesFor: the head subsumes the step that set it (same second)", () => {
  const nodes = nodesFor({
    task: "LIA 12",
    decision: {
      class: "agent",
      reviewer: "rev",
      reason: "sensitive path",
      decided_at: "2026-11-22T10:00:00Z",
      decided_by: "board",
    },
    trace: [
      { at: "2026-11-22T09:00:00Z", kind: "task-created", summary: "created (by alice)" },
      // the decision's own event — the record and the event are two
      // clock reads, so the match is on the truncated instant
      { at: "2026-11-22T10:00:00Z", kind: "review-decision", summary: "decision: agent (rev) — sensitive path" },
      { at: "2026-11-22T11:00:00Z", kind: "approved", summary: "approved by rev" },
    ],
  });
  // the review-decision step is dropped (the head IS it); the rest stays
  assert.equal(nodes.length, 3);
  assert.deepEqual(
    nodes.map((n) => n.kind),
    ["decision", "task-created", "approved"],
  );
});

test("nodesFor: a decision record with nano precision still de-dupes", () => {
  const nodes = nodesFor({
    task: "LIA 13",
    decision: {
      class: "agent",
      reviewer: "rev",
      reason: "sensitive path",
      decided_at: "2026-11-22T10:00:00.481516203Z", // RFC3339Nano
      decided_by: "board",
    },
    trace: [
      { at: "2026-11-22T10:00:00Z", kind: "review-decision", summary: "decision: agent (rev) — sensitive path" },
    ],
  });
  assert.equal(nodes.length, 1);
  assert.equal(nodes[0].isDecision, true);
});

test("nodesFor: an OLDER decision step stays (history, not duplication)", () => {
  const nodes = nodesFor({
    task: "LIA 14",
    decision: {
      class: "agent",
      reviewer: "rev",
      reason: "the second call",
      decided_at: "2026-11-22T11:00:00Z",
      decided_by: "board",
    },
    trace: [
      { at: "2026-11-22T09:00:00Z", kind: "task-created", summary: "created (by alice)" },
      { at: "2026-11-22T10:00:00Z", kind: "review-decision", summary: "decision: agent (rev) — the first call" },
    ],
  });
  // both decision beats render: the head (11:00) and the older step (10:00)
  assert.equal(nodes.length, 3);
  assert.deepEqual(
    nodes.map((n) => n.kind),
    ["decision", "task-created", "review-decision"],
  );
});

test("nodesFor: no decision and no trace is empty", () => {
  assert.deepEqual(nodesFor({ task: "LIA 9", trace: [] }), []);
});

test("nodesFor: a trace with no decision starts at the first step", () => {
  const nodes = nodesFor({
    task: "LIA 10",
    trace: [{ at: "2026-11-22T09:00:00Z", kind: "task-created", summary: "created (by alice)" }],
  });
  assert.equal(nodes.length, 1);
  assert.equal(nodes[0].isDecision, false);
  assert.equal(nodes[0].label, "created");
  assert.equal(nodes[0].dwell, ""); // the first node has no predecessor
});

test("nodeGraphSvg: the deterministic string (spine, nodes, the head ring)", () => {
  const svg = nodeGraphSvg(nodesFor(trace));
  // the root attributes (natural-sized, an img role)
  assert.ok(svg.startsWith('<svg viewBox="0 0 340 '));
  assert.ok(svg.endsWith("</svg>"));
  assert.ok(svg.includes('role="img"'));
  // 4 nodes → a spine connecting first to last
  assert.ok(svg.includes("<line "));
  // the head is ringed (a stroked circle in the decision tone)
  assert.ok(svg.includes('stroke="var(--key)"'));
  // every node's tone and label is present
  assert.ok(svg.includes("var(--violet)"));
  assert.ok(svg.includes("var(--emerald)"));
  assert.ok(svg.includes(">created<"));
  assert.ok(svg.includes(">approved<"));
  // the compact instants ride the label row
  assert.ok(svg.includes("11-22 09:00"));
  assert.ok(svg.includes("11-22 09:30"));
  assert.ok(svg.includes("11-22 11:00"));
});

test("nodeGraphSvg: the dwell labels sit on the spine (and only where real)", () => {
  const svg = nodeGraphSvg(nodesFor(trace));
  // two real gaps (30m, 1h 30m); the head→creation edge is out of order
  // and renders none
  const labels = svg.match(/font-size="9"/g) ?? [];
  assert.equal(labels.length, 2);
  assert.ok(svg.includes(">30m<"));
  assert.ok(svg.includes(">1h 30m<"));
});

test("nodeGraphSvg: a single node has no spine and no dwell label", () => {
  const svg = nodeGraphSvg(
    nodesFor({
      task: "LIA 8",
      trace: [{ at: "2026-11-22T09:00:00Z", kind: "task-created", summary: "created (by alice)" }],
    }),
  );
  assert.ok(!svg.includes("<line "));
  assert.ok(!svg.includes('font-size="9"'));
  assert.ok(svg.includes("var(--violet)"));
});

test("nodeGraphSvg: the text is escaped (an & in a summary is &amp;)", () => {
  const svg = nodeGraphSvg(
    nodesFor({
      task: "LIA 11",
      trace: [{ at: "2026-11-22T09:00:00Z", kind: "task-moved", summary: "moved a & b → c" }],
    }),
  );
  assert.ok(svg.includes("a &amp; b &rarr; c") || svg.includes("a &amp; b"));
  assert.ok(!svg.includes("moved a & b"));
});
