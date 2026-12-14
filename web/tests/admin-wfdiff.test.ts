// admin-wfdiff.test.ts — the pre-save diff preview (LIA-942): the
// whole-replace workflow PUT's impact, diffed draft-vs-loaded and
// rendered above the save controls. The diff is visibility, not a
// gate — these pins carry the logic: every category (statuses
// added/removed, role changes, the end-role flags + the gate, the
// claim / attention / gated_by / proof conf, the sensitive paths, the
// reorder, the routing shape) renders with old and new values; an
// identical draft shows the no-changes state; the save path is pinned
// either way. Pinned against the EMITTED dist/ (npm run build first)
// and the shell (internal/api/board.html), like the other view pins.
import { test } from "node:test";
import assert from "node:assert";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import {
  fmtWfVal,
  wfDiff,
  wfDiffCount,
} from "../dist/admin.js";

const here = fileURLToPath(new URL(".", import.meta.url));
const adminJs = readFileSync(join(here, "..", "dist", "admin.js"), "utf8");
const boardHtml = readFileSync(
  join(here, "..", "..", "internal", "api", "board.html"),
  "utf8",
);

// The diff shape, mirrored for the test: the emitted dist carries no
// declaration file, and TS's inference over the JS object literals
// narrows the diff's arrays to never[]. The mirror is the contract the
// pins read; diffOf types every call's result.
interface TChange {
  field: string;
  from: unknown;
  to: unknown;
}
interface TStatusChange {
  kind: "added" | "removed" | "changed";
  key: string;
  role?: string;
  changes: TChange[];
}
interface TDiff {
  statuses: TStatusChange[];
  order: TChange | null;
  claim: TChange[];
  attention: TChange[];
  gated_by: TChange | null;
  routing: { from: number; to: number } | null;
  sensitive_added: string[];
  sensitive_removed: string[];
  auto_merge: TChange[];
  other: TChange[];
}
const diffOf = (base: any, draft: any): TDiff => wfDiff(base, draft);

// A W1Default-shaped workflow with the R2 fields a board may carry
// (the live board's shape: routing + sensitive paths present).
// (any: the fixtures mutate optional fields the literal shape lacks.)
const wf = (): any => ({
  statuses: [
    { key: "backlog", label: "Backlog", role: "start" },
    { key: "ready", label: "Ready", role: "ready" },
    { key: "in_progress", label: "In progress", role: "active" },
    { key: "review", label: "Review", role: "review" },
    { key: "done", label: "Done", role: "end", requires_note: true },
    { key: "cancelled", label: "Cancelled", role: "end" },
    { key: "blocked", label: "Blocked", role: "blocked" },
  ],
  claim: { from: "ready", to: "in_progress", ttl_min: 30, max_held: 1 },
  review: {
    gated_by: "reviewer",
    routing: [
      { if: "label:no-review", class: "none" },
      { if: "default", class: "none" },
    ],
    sensitive_paths: ["go.mod", "openapi.json"],
  },
  attention: { active_stale_min: 240, blocked_stale_min: 720 },
  auto_merge: { proof: "bar" },
});

const clone = (w: any) => JSON.parse(JSON.stringify(w));

// The change entry for one field of a list, or undefined.
const field = (list: TChange[], name: string) => list.find((c) => c.field === name);

// --- the no-changes state -------------------------------------------------

test("wfDiff: an identical draft is empty — the no-changes state", () => {
  const base = wf();
  const d = diffOf(base, clone(base));
  assert.equal(wfDiffCount(d), 0);
  assert.deepEqual(d.statuses, []);
  assert.equal(d.order, null);
  assert.deepEqual(d.claim, []);
  assert.deepEqual(d.attention, []);
  assert.equal(d.gated_by, null);
  assert.equal(d.routing, null);
  assert.deepEqual(d.sensitive_added, []);
  assert.deepEqual(d.sensitive_removed, []);
  assert.deepEqual(d.auto_merge, []);
  assert.deepEqual(d.other, []);
});

// --- statuses: added / removed / role / flags / gate ----------------------

test("wfDiff: a status added / removed carries its key and role", () => {
  const base = wf();
  const draft = clone(base);
  draft.statuses.push({ key: "wontfix", label: "Won't fix", role: "end" });
  draft.statuses = draft.statuses.filter((s: any) => s.key !== "cancelled");
  const d = diffOf(base, draft);
  const added = d.statuses.find((s) => s.kind === "added");
  const removed = d.statuses.find((s) => s.kind === "removed");
  assert.equal(added?.key, "wontfix");
  assert.equal(added?.role, "end");
  assert.equal(removed?.key, "cancelled");
  assert.equal(removed?.role, "end");
  // The added/removed rows do not spawn an order line — the sequence
  // change is derivative of the rows already named.
  assert.equal(d.order, null);
});

test("wfDiff: a role change is named on the status", () => {
  const base = wf();
  const draft = clone(base);
  draft.statuses.find((s: any) => s.key === "review").role = "end";
  const d = diffOf(base, draft);
  const changed = d.statuses.find((s) => s.kind === "changed");
  assert.equal(changed?.key, "review");
  const role = field(changed!.changes, "role");
  assert.deepEqual([role?.from, role?.to], ["review", "end"]);
});

test("wfDiff: a label change renders old and new", () => {
  const base = wf();
  const draft = clone(base);
  draft.statuses.find((s: any) => s.key === "done").label = "Completed";
  const d = diffOf(base, draft);
  const changed = d.statuses.find((s) => s.kind === "changed");
  assert.equal(changed?.key, "done");
  const label = field(changed!.changes, "label");
  assert.deepEqual([label?.from, label?.to], ["Done", "Completed"]);
});

test("wfDiff: the end-role flags change (requires_note / requires_artifact)", () => {
  const base = wf();
  const draft = clone(base);
  const done = draft.statuses.find((s: any) => s.key === "done");
  done.requires_note = false;
  done.requires_artifact = true;
  const d = diffOf(base, draft);
  const changed = d.statuses.find((s) => s.kind === "changed");
  assert.equal(changed?.key, "done");
  const note = field(changed!.changes, "requires_note");
  const art = field(changed!.changes, "requires_artifact");
  assert.deepEqual([note?.from, note?.to], [true, false]);
  assert.deepEqual([art?.from, art?.to], [undefined, true]);
});

test("wfDiff: the gate — presence and content, null vs absent is not a change", () => {
  const base = wf();
  const draft = clone(base);
  const gate = { cmd: "/usr/local/bin/standing-bar", argv: ["--head"] };
  draft.statuses.find((s: any) => s.key === "done").gate = gate;
  let d = diffOf(base, draft);
  let gateChange = field(d.statuses.find((s) => s.kind === "changed")!.changes, "gate");
  assert.deepEqual([gateChange?.from, gateChange?.to], [null, gate]);
  // The new base carries the gate: clearing it is a removal.
  const cleared = clone(draft);
  delete cleared.statuses.find((s: any) => s.key === "done").gate;
  d = diffOf(draft, cleared);
  gateChange = field(d.statuses.find((s) => s.kind === "changed")!.changes, "gate");
  assert.deepEqual([gateChange?.from, gateChange?.to], [gate, null]);
  // undefined vs null on the gate: both mean ungated — no diff.
  const bare = clone(base); // done carries no gate
  const bareNulled = clone(bare);
  bareNulled.statuses.find((s: any) => s.key === "done").gate = null;
  assert.equal(wfDiffCount(diffOf(bare, bareNulled)), 0, "gate null vs absent is not a change");
});

test("wfDiff: the reorder — the same set in a new sequence", () => {
  const base = wf();
  const draft = clone(base);
  draft.statuses = [draft.statuses[1], draft.statuses[0], ...draft.statuses.slice(2)];
  const d = diffOf(base, draft);
  assert.deepEqual(d.statuses, [], "a pure reorder names no status row");
  assert.ok(d.order, "the reorder must render");
  assert.equal(d.order!.field, "order");
  assert.deepEqual([d.order!.from, d.order!.to], [
    "backlog, ready, in_progress, review, done, cancelled, blocked",
    "ready, backlog, in_progress, review, done, cancelled, blocked",
  ]);
});

// --- the conf objects ------------------------------------------------------

test("wfDiff: the claim conf — ttl, max_held, max_attempts, from/to", () => {
  const base = wf();
  const draft = clone(base);
  draft.claim.ttl_min = 45;
  draft.claim.max_held = 2;
  draft.claim.max_attempts = 5;
  draft.claim.to = "review";
  const d = diffOf(base, draft);
  assert.deepEqual([field(d.claim, "ttl_min")?.from, field(d.claim, "ttl_min")?.to], [30, 45]);
  assert.deepEqual([field(d.claim, "max_held")?.from, field(d.claim, "max_held")?.to], [1, 2]);
  assert.deepEqual([field(d.claim, "max_attempts")?.from, field(d.claim, "max_attempts")?.to], [undefined, 5]);
  assert.deepEqual([field(d.claim, "to")?.from, field(d.claim, "to")?.to], ["in_progress", "review"]);
  // Untouched fields stay silent.
  assert.equal(field(d.claim, "from"), undefined);
});

test("wfDiff: the attention thresholds — every field, absent included", () => {
  const base = wf();
  const draft = clone(base);
  draft.attention.active_stale_min = 120;
  draft.attention.review_unclaimed_min = 60;
  draft.attention.reviewer_stale_days = 3;
  draft.attention.cost_bound = 2.5;
  draft.attention.due_overdue = true;
  const d = diffOf(base, draft);
  assert.deepEqual([field(d.attention, "active_stale_min")?.from, field(d.attention, "active_stale_min")?.to], [240, 120]);
  assert.deepEqual([field(d.attention, "review_unclaimed_min")?.from, field(d.attention, "review_unclaimed_min")?.to], [undefined, 60]);
  assert.deepEqual([field(d.attention, "reviewer_stale_days")?.from, field(d.attention, "reviewer_stale_days")?.to], [undefined, 3]);
  assert.deepEqual([field(d.attention, "cost_bound")?.from, field(d.attention, "cost_bound")?.to], [undefined, 2.5]);
  assert.deepEqual([field(d.attention, "due_overdue")?.from, field(d.attention, "due_overdue")?.to], [undefined, true]);
  // Untouched fields stay silent.
  assert.equal(field(d.attention, "blocked_stale_min"), undefined);
});

test("wfDiff: an extra key inside a conf object is not blind (raw-JSON edits)", () => {
  const base = wf();
  const draft = clone(base);
  draft.attention.future_field = 7;
  const d = diffOf(base, draft);
  const extra = field(d.attention, "future_field");
  assert.deepEqual([extra?.from, extra?.to], [undefined, 7]);
});

test("wfDiff: gated_by and the proof mode", () => {
  const base = wf();
  const draft = clone(base);
  draft.review.gated_by = "none";
  draft.auto_merge.proof = "relaxed";
  const d = diffOf(base, draft);
  assert.deepEqual([d.gated_by?.from, d.gated_by?.to], ["reviewer", "none"]);
  assert.equal(d.auto_merge.length, 1);
  const proof = field(d.auto_merge, "proof");
  assert.deepEqual([proof?.field, proof?.from, proof?.to], ["proof", "bar", "relaxed"]);
  // proof cleared to the engine default (the key absent).
  const cleared = clone(draft);
  delete cleared.auto_merge;
  const d2 = diffOf(draft, cleared);
  assert.equal(d2.auto_merge.length, 1);
  const clearedProof = field(d2.auto_merge, "proof");
  assert.deepEqual([clearedProof?.from, clearedProof?.to], ["relaxed", undefined]);
});

test("wfDiff: the per-board posture (enabled, LIA-968)", () => {
  const base = wf();
  // absent → explicit false (the board stands its merge act down).
  const draft = clone(base);
  draft.auto_merge.enabled = false;
  const d = diffOf(base, draft);
  const en = field(d.auto_merge, "enabled");
  assert.deepEqual([en?.field, en?.from, en?.to], ["enabled", undefined, false]);
  // false → absent (inherit again).
  const cleared = clone(draft);
  delete cleared.auto_merge.enabled;
  const d2 = diffOf(draft, cleared);
  const un = field(d2.auto_merge, "enabled");
  assert.deepEqual([un?.field, un?.from, un?.to], ["enabled", false, undefined]);
  // The diff tracks the STORED JSON: absent → true is a field change
  // even though both inherit behaviorally (the engine's law — a board
  // cannot opt in — is pinned on the Go side). true → false is a
  // real posture change.
  const on = clone(base);
  on.auto_merge.enabled = true;
  const dOn = diffOf(base, on);
  assert.deepEqual([field(dOn.auto_merge, "enabled")?.from, field(dOn.auto_merge, "enabled")?.to], [undefined, true]);
  const off = clone(on);
  off.auto_merge.enabled = false;
  const d3 = diffOf(on, off);
  assert.deepEqual([field(d3.auto_merge, "enabled")?.from, field(d3.auto_merge, "enabled")?.to], [true, false]);
});

test("wfDiff: the routing table's shape", () => {
  const base = wf();
  const draft = clone(base);
  draft.review.routing.push({ if: "sensitive", class: "human" });
  const d = diffOf(base, draft);
  assert.deepEqual(d.routing, { from: 2, to: 3 });
  // An identical table: no line.
  assert.equal(diffOf(base, clone(base)).routing, null);
  // Absent vs present.
  const bare = clone(base);
  delete bare.review.routing;
  const d2 = diffOf(bare, base);
  assert.deepEqual(d2.routing, { from: 0, to: 2 });
});

test("wfDiff: the sensitive paths — added and removed", () => {
  const base = wf();
  const draft = clone(base);
  draft.review.sensitive_paths = ["go.mod", "internal/store/", ".github/workflows/"];
  const d = diffOf(base, draft);
  assert.deepEqual(d.sensitive_added, ["internal/store/", ".github/workflows/"]);
  assert.deepEqual(d.sensitive_removed, ["openapi.json"]);
});

test("wfDiff: an unknown top-level key is named (not blind)", () => {
  const base = wf();
  const draft = clone(base);
  draft.experimental = { flag: true };
  const d = diffOf(base, draft);
  assert.equal(d.other.length, 1);
  const exp = field(d.other, "experimental");
  assert.deepEqual([exp?.from, exp?.to], [undefined, { flag: true }]);
});

test("wfDiff: a mixed edit counts every row", () => {
  const base = wf();
  const draft = clone(base);
  draft.statuses.push({ key: "wontfix", label: "Won't fix", role: "end" });
  draft.statuses.find((s: any) => s.key === "blocked").role = "end";
  draft.claim.ttl_min = 60;
  draft.review.gated_by = "none";
  draft.review.sensitive_paths.push("internal/");
  draft.auto_merge.proof = "relaxed";
  const d = diffOf(base, draft);
  // rows: added(1) + changed blocked(1) + claim ttl(1) + gated_by(1) +
  // sensitive added(1) + proof(1) = 6.
  assert.equal(wfDiffCount(d), 6);
});

// --- the value vocabulary ---------------------------------------------------

test("fmtWfVal: the page's value vocabulary", () => {
  assert.equal(fmtWfVal(undefined), "(absent)");
  assert.equal(fmtWfVal(null), "null");
  assert.equal(fmtWfVal(true), "on");
  assert.equal(fmtWfVal(false), "off");
  assert.equal(fmtWfVal(""), '""');
  assert.equal(fmtWfVal("go.mod"), "go.mod");
  assert.equal(fmtWfVal(45), "45");
  assert.equal(fmtWfVal(2.5), "2.5");
  assert.equal(fmtWfVal({ a: 1 }), '{"a":1}');
  assert.equal(fmtWfVal(["a", "b"]), '["a","b"]');
});

// --- the emitted surface ----------------------------------------------------

test("the emitted dist carries the preview and the save path either way (LIA-942)", () => {
  // The preview: the box, the no-changes state, the pending head, the
  // section/row vocabulary, the old/new value spans.
  for (const s of [
    "wf-diff",
    "wf-d-head",
    "wf-d-sec",
    "wf-d-row",
    "wf-d-old",
    "wf-d-new",
    "no changes against the loaded workflow",
    "pending — the save replaces the whole workflow",
  ]) {
    assert.ok(adminJs.includes(s), `the preview must emit ${JSON.stringify(s)}`);
  }
  // The save path is pinned either way: the explicit save button and
  // the setWorkflow call are still emitted — the diff adds a box, it
  // never gates the save.
  assert.ok(adminJs.includes("save workflow"), "the save button must still be emitted");
  assert.ok(adminJs.includes("setWorkflow"), "the save path must still call setWorkflow");
});

test("the shell styles the preview (LIA-942)", () => {
  for (const css of [
    "#admin .wf-diff {",
    "#admin .wf-diff .wf-d-head {",
    "#admin .wf-diff .wf-d-sec {",
    "#admin .wf-diff .wf-d-row {",
    "#admin .wf-diff .wf-d-old {",
    "#admin .wf-diff .wf-d-new {",
    "#admin .wf-diff .wf-d-sign.wf-d-add {",
    "#admin .wf-diff .wf-d-sign.wf-d-del {",
  ]) {
    assert.ok(boardHtml.includes(css), `board.html must carry the CSS rule ${css}`);
  }
});
