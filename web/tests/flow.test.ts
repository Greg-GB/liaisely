/**
 * Unit tests for the Flow view's laws (LIA-910): the nodes from the
 * workflow array, the edges from the drag law (moveTargets — one
 * source of truth), the rules from the conf structs, and the emitted
 * dist markers. Runtime imports point at the EMITTED dist/ (the bytes
 * the binary serves — npm run build first); the type imports stay at
 * src (erased at runtime, checked by tsc).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { flowEdges, flowNodes, flowRules, flowSvg } from "../dist/flow.js";
import type { Task, Workflow } from "../src/api.js";

const WF: Workflow = {
  statuses: [
    { key: "backlog", label: "backlog", role: "start" },
    { key: "ready", label: "ready", role: "ready" },
    { key: "in_progress", label: "in progress", role: "active" },
    { key: "review", label: "review", role: "review" },
    { key: "done", label: "done", role: "end", requires_note: true, requires_artifact: true },
    { key: "blocked", label: "blocked", role: "blocked" },
    { key: "cancelled", label: "cancelled", role: "end", gate: { cmd: "/bin/true" } },
  ],
  claim: { from: "ready", to: "in_progress", ttl_min: 30, max_held: 1 },
  review: { gated_by: "opencode" },
  attention: { active_stale_min: 240 },
  auto_merge: { proof: "relaxed" },
};

const task = (over: Partial<Task>): Task =>
  ({ status: "ready", assignee: "", ...over }) as Task;

test("flowNodes: one node per status in array order, with counts, holders, badges", () => {
  const tasks = [
    task({ status: "ready", assignee: "hermes" }),
    task({ status: "ready", assignee: "hermes" }), // the same agent: one dot
    task({ status: "ready", assignee: "pi" }),
    task({ status: "done", assignee: "opencode" }),
  ];
  const nodes = flowNodes(WF, tasks);
  assert.deepEqual(
    nodes.map((n) => n.key),
    WF.statuses.map((s) => s.key), // the array IS the state machine
  );
  const ready = nodes.find((n) => n.key === "ready")!;
  assert.equal(ready.count, 3);
  assert.deepEqual(ready.holders, ["hermes", "pi"]);
  assert.deepEqual(nodes.find((n) => n.key === "done")!.badges, ["note", "artifact"]);
  assert.deepEqual(nodes.find((n) => n.key === "cancelled")!.badges, ["gate"]);
  assert.deepEqual(nodes.find((n) => n.key === "backlog")!.badges, []);
});

test("flowEdges: the drag law's own offers — one source of truth", () => {
  const edges = flowEdges(WF);
  // A ready row's claim offer is an edge (ready → claim.to), marked.
  assert.ok(edges.some((e) => e.from === "ready" && e.to === "in_progress" && e.claim));
  // Every status offers every other status (the move menu's law) — the
  // engine stays the referee on the wire; these are the page's offers.
  for (const s of WF.statuses) {
    for (const t of WF.statuses) {
      if (s.key === t.key) continue;
      assert.ok(edges.some((e) => e.from === s.key && e.to === t.key), `${s.key} → ${t.key}`);
    }
  }
  // No self-edges, and the claim edge is not doubled as a status edge.
  assert.ok(!edges.some((e) => e.from === e.to));
  assert.equal(edges.filter((e) => e.from === "ready" && e.to === "in_progress").length, 1);
});

test("flowRules: the conf structs as plain text", () => {
  const rules = flowRules(WF);
  assert.ok(
    rules.some((r) => r.includes("claim: ready → in_progress") && r.includes("TTL 30m") && r.includes("max 1 held")),
    "the claim law reads from the conf",
  );
  assert.ok(rules.some((r) => r.includes("review: gated by opencode")));
  // An absent bound says the engine default (the api.ts conf comments).
  assert.ok(rules.some((r) => r.includes("active stale 240m") && r.includes("blocked stale 720m")));
  assert.ok(rules.some((r) => r.includes("auto-merge: proof relaxed")));
});

test("flowSvg: both layouts carry the nodes and the edges", () => {
  const nodes = flowNodes(WF, []);
  for (const svg of [flowSvg(WF, nodes, false), flowSvg(WF, nodes, true)]) {
    for (const s of WF.statuses) assert.ok(svg.includes(`data-status="${s.key}"`));
    assert.ok(svg.includes("flow-edge-claim"), "the claim edge wears its class");
    // No SVG marker ids — the styling rides classes (LIA-536).
    assert.ok(!svg.includes("<marker"));
  }
});

test("the emitted dist carries the Flow view's wiring (LIA-910)", () => {
  const main = readFileSync(new URL("../dist/main.js", import.meta.url), "utf8");
  assert.ok(main.includes('"flow-page"'), "main.ts targets the flow page container");
  const flow = readFileSync(new URL("../dist/flow.js", import.meta.url), "utf8");
  assert.ok(flow.includes("flow-rule"), "the rules panel carries its class");
  assert.ok(flow.includes("flow-node"), "the nodes carry their class");
});