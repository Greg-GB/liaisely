/**
 * Unit tests for the page's write-surface helpers (M12, LIA-154):
 * the move-target offers (the workflow-legal-move surface: the claim
 * verb on a ready-role row, one offer per other status — the engine
 * stays the referee), the @mention option list, and the canonical
 * error text.
 *
 * Runtime imports point at the EMITTED dist/ (the bytes the binary
 * serves — npm run build first); the type imports stay at src (erased
 * at runtime, checked by tsc).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { LiaiselyError } from "../dist/api.js";
import {
  createSpec,
  describeError,
  dropTargets,
  mentionOptions,
  moveTargets,
  performDrop,
  splitList,
} from "../dist/moves.js";
import type { Task, TaskSpec, Workflow } from "../src/api.ts";

const WF: Workflow = {
  statuses: [
    { key: "backlog", label: "Backlog", role: "start" },
    { key: "ready", label: "Ready", role: "ready" },
    { key: "in_progress", label: "In Progress", role: "active" },
    { key: "review", label: "Review", role: "review" },
    { key: "done", label: "Done", role: "end", requires_note: true },
    { key: "blocked", label: "Blocked", role: "blocked" },
    { key: "cancelled", label: "Cancelled", role: "end" },
  ],
  claim: { from: "ready", to: "in_progress", ttl_min: 30, max_held: 1 },
  review: { gated_by: "none" },
};

const T = (status: string): Task =>
  ({
    id: 1,
    key: "LIA-1",
    board: "b",
    title: "t",
    description: "",
    status,
    priority: 2,
    assignee: "",
    reviewer: "",
    labels: [],
    parent: null,
    blocked_by: [],
    claim_expires_at: null,
    created_by: "x",
    updated_by: "x",
    created_at: "2026-11-01T00:00:00Z",
    updated_at: "2026-11-01T00:00:00Z",
    version: 1,
  }) as Task;

test("moveTargets: a ready row offers claim first, then every other status", () => {
  const out = moveTargets(T("ready"), WF);
  assert.equal(out[0].kind, "claim");
  assert.equal(out[0].to, "in_progress");
  const rest = out.slice(1).map((t) => t.to);
  assert.deepEqual(rest, [
    "backlog", "in_progress", "review", "done", "blocked", "cancelled",
  ]);
  assert.ok(!rest.includes("ready"), "the current status is never an offer");
  for (const t of out.slice(1)) assert.equal(t.kind, "status");
});

test("moveTargets: a non-ready row offers every other status, no claim", () => {
  const out = moveTargets(T("in_progress"), WF);
  assert.ok(!out.some((t) => t.kind === "claim"));
  assert.deepEqual(
    out.map((t) => t.to),
    ["backlog", "ready", "review", "done", "blocked", "cancelled"],
  );
});

test("moveTargets: an end-role row offers the non-terminal exits and the other end", () => {
  const out = moveTargets(T("done"), WF);
  assert.deepEqual(
    out.map((t) => t.to),
    ["backlog", "ready", "in_progress", "review", "blocked", "cancelled"],
  );
});

test("moveTargets: an unknown status (a workflow edit mid-session) offers everything else", () => {
  const out = moveTargets(T("weird"), WF);
  assert.equal(out.length, WF.statuses.length);
  assert.ok(!out.some((t) => t.to === "weird"));
});

test("moveTargets: no workflow -> no offers (the engine is still the law)", () => {
  assert.deepEqual(moveTargets(T("ready"), null), []);
  assert.deepEqual(moveTargets(T("ready"), undefined), []);
});

test("dropTargets: the move menu's offers, flattened (M13, LIA-376)", () => {
  // A ready row: the claim offer and the in_progress status offer
  // collapse to the same key — the drop is the move verb either way.
  assert.deepEqual(dropTargets(T("ready"), WF), [
    "in_progress",
    "backlog",
    "review",
    "done",
    "blocked",
    "cancelled",
  ]);
  assert.deepEqual(dropTargets(T("in_progress"), WF), [
    "backlog",
    "ready",
    "review",
    "done",
    "blocked",
    "cancelled",
  ]);
  assert.deepEqual(dropTargets(T("ready"), null), []);
  assert.deepEqual(dropTargets(T("ready"), undefined), []);
});

test("the drop path calls the move verb exactly once (M13, LIA-376)", async () => {
  const calls: Array<[string, string, string, string, number]> = [];
  const write = {
    moveTask: async (
      board: string,
      key: string,
      status: string,
      note: string,
      version: number,
    ) => {
      calls.push([board, key, status, note, version]);
    },
  };
  const moved = await performDrop(
    write,
    "b",
    T("ready"),
    "in_progress",
    "  dragged  ",
    WF,
  );
  assert.equal(moved, true);
  assert.equal(calls.length, 1, "the drop writes exactly once");
  assert.deepEqual(calls[0], ["b", "LIA-1", "in_progress", "dragged", 1]);
});

test("the drop path never writes for an illegal target (M13, LIA-376)", async () => {
  const calls: Array<unknown[]> = [];
  const write = {
    moveTask: async (...a: unknown[]) => {
      calls.push(a);
    },
  };
  // the row's own status is never a target
  assert.equal(
    await performDrop(write, "b", T("ready"), "ready", "n", WF),
    false,
  );
  // no workflow -> no offers -> no write
  assert.equal(
    await performDrop(write, "b", T("ready"), "in_progress", "n", null),
    false,
  );
  assert.equal(calls.length, 0, "no write for an illegal target");
});

test("splitList: split, trimmed, empties dropped (M13, LIA-377)", () => {
  assert.deepEqual(splitList("a, ,b ,"), ["a", "b"]);
  assert.deepEqual(splitList("a,b,c"), ["a", "b", "c"]);
  assert.deepEqual(splitList(""), []);
  assert.deepEqual(splitList("  "), []);
});

test("createSpec: filled fields carried, due folded to the wire form (M13, LIA-377)", () => {
  const spec = createSpec({
    title: "  file the row  ",
    description: "  context + acceptance  ",
    priority: 3,
    status: "ready",
    labels: "ui, admin ,",
    due: "2026-11-16",
    parent: "  LIA-9  ",
    blockedBy: "LIA-1, LIA-2",
    risk: "medium",
  });
  const want: TaskSpec = {
    title: "file the row",
    description: "context + acceptance",
    priority: 3,
    status: "ready",
    labels: ["ui", "admin"],
    due: "2026-11-16T00:00:00Z",
    parent: "LIA-9",
    blocked_by: ["LIA-1", "LIA-2"],
    risk: "medium",
  };
  assert.deepEqual(spec, want);
});

test("createSpec: empty fields are omitted, never empty arrays or strings (M13, LIA-377)", () => {
  const spec = createSpec({
    title: "bare",
    description: "   ",
    priority: 2,
    status: "",
    labels: " ,  ",
    due: "",
    parent: "  ",
    blockedBy: " , ",
    risk: "",
  });
  assert.deepEqual(spec, { title: "bare", priority: 2 });
  assert.ok(!("labels" in spec));
  assert.ok(!("due" in spec));
  assert.ok(!("parent" in spec));
  assert.ok(!("blocked_by" in spec));
  assert.ok(!("status" in spec));
  assert.ok(!("description" in spec));
  assert.ok(!("risk" in spec));
});

test("mentionOptions: the who list, sorted, empty names dropped", () => {
  assert.deepEqual(
    mentionOptions([
      { name: "hermes", alive: true, last_seen: "x" },
      { name: "opencode", alive: true, last_seen: "x" },
      { name: "", alive: false, last_seen: "x" },
      { name: "a2a", alive: true, last_seen: "x" },
    ]),
    ["a2a", "hermes", "opencode"],
  );
  assert.deepEqual(mentionOptions([]), []);
});

test("describeError: the canonical line (code leads, key trails)", () => {
  const e = new LiaiselyError(
    "FORBIDDEN_TRANSITION",
    "no path from in_progress to done (review gate)",
    "LIA-9",
    false,
    409,
  );
  assert.equal(describeError(e), "FORBIDDEN_TRANSITION: no path from in_progress to done (review gate) (LIA-9)");
});

test("describeError: no key when the error is not task-scoped", () => {
  const e = new LiaiselyError("NOTE_REQUIRED", "done requires an evidence note", "", false, 409);
  assert.equal(describeError(e), "NOTE_REQUIRED: done requires an evidence note");
});

test("describeError: a non-envelope error falls back to its message", () => {
  assert.equal(describeError(new Error("network down")), "network down");
});
