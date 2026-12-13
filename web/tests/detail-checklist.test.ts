/**
 * The checklist pin (the steps feature, PR 2; LIA-718): the detail
 * overlay's checklist — the task's steps as a list with a done/cancelled
 * toggle per step, an "add a step" affordance, and an "n of m steps done"
 * progress line. Pure helpers, pinned on the EMITTED dist/ (npm run build
 * first), like the other module pins:
 *
 * - stepNext: the toggle semantics (a step in `to` reverts to pending,
 *   otherwise it moves to `to` — no dead end);
 * - stepsProgress: the at-a-glance "n of m steps done" line;
 * - stepsToggled: the new list with one step moved (out-of-range is a
 *   no-op, so the re-based retry never crashes);
 * - stepsAdded: the new list with a fresh pending step appended.
 *
 * Plus the wiring on the emitted dist/detail.js: the progress line, the
 * add/toggle affordances, and the whole-list patch call.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  stepNext,
  stepsProgress,
  stepsToggled,
  stepsAdded,
} from "../dist/detail.js";
import type { Step } from "../src/api.ts";

test("stepNext: toggle to, revert from, never a dead end", () => {
  // pending -> done / cancelled
  assert.equal(stepNext("pending", "done"), "done");
  assert.equal(stepNext("pending", "cancelled"), "cancelled");
  // already in `to` -> back to pending (no dead end)
  assert.equal(stepNext("done", "done"), "pending");
  assert.equal(stepNext("cancelled", "cancelled"), "pending");
  // the other state is untouched by a different toggle
  assert.equal(stepNext("done", "cancelled"), "cancelled");
  assert.equal(stepNext("cancelled", "done"), "done");
});

test("stepsProgress: n of m steps done (done only)", () => {
  assert.equal(stepsProgress([]), "0 of 0 steps done");
  assert.equal(
    stepsProgress([
      { text: "a", state: "pending" },
      { text: "b", state: "done" },
      { text: "c", state: "done" },
      { text: "d", state: "cancelled" },
    ]),
    "2 of 4 steps done",
  );
  // cancelled is not done
  assert.equal(
    stepsProgress([{ text: "a", state: "cancelled" }]),
    "0 of 1 steps done",
  );
});

test("stepsToggled: move one step, leave the rest, no dead end", () => {
  const steps: Step[] = [
    { text: "a", state: "pending" },
    { text: "b", state: "pending" },
  ];
  // mark the first done
  assert.deepEqual(stepsToggled(steps, 0, "done"), [
    { text: "a", state: "done" },
    { text: "b", state: "pending" },
  ]);
  // toggle it back to pending (no dead end)
  assert.deepEqual(stepsToggled(stepsToggled(steps, 0, "done"), 0, "done"), [
    { text: "a", state: "pending" },
    { text: "b", state: "pending" },
  ]);
  // mark the second cancelled
  assert.deepEqual(stepsToggled(steps, 1, "cancelled"), [
    { text: "a", state: "pending" },
    { text: "b", state: "cancelled" },
  ]);
  // the original list is untouched (pure)
  assert.deepEqual(steps, [
    { text: "a", state: "pending" },
    { text: "b", state: "pending" },
  ]);
});

test("stepsToggled: an out-of-range index is a no-op", () => {
  const steps: Step[] = [{ text: "a", state: "pending" }];
  // the re-based retry on a moved (shorter) row never crashes
  assert.deepEqual(stepsToggled(steps, 5, "done"), [
    { text: "a", state: "pending" },
  ]);
  assert.deepEqual(stepsToggled([], 0, "done"), []);
});

test("stepsAdded: append a fresh pending step", () => {
  const steps: Step[] = [{ text: "a", state: "done" }];
  assert.deepEqual(stepsAdded(steps, "b"), [
    { text: "a", state: "done" },
    { text: "b", state: "pending" },
  ]);
  // from empty
  assert.deepEqual(stepsAdded([], "first"), [
    { text: "first", state: "pending" },
  ]);
});

test("the emitted detail.js wires the checklist (LIA-718)", () => {
  const detail = readFileSync(new URL("../dist/detail.js", import.meta.url), "utf8");
  // the section header
  assert.ok(detail.includes('"checklist"'), "the checklist section header");
  // the progress line renders through the pure helper
  assert.ok(detail.includes("stepsProgress"), "the progress line");
  // the toggle and add affordances render through the pure helpers
  assert.ok(detail.includes("stepsToggled"), "the done/cancelled toggles");
  assert.ok(detail.includes("stepsAdded"), "the add-a-step affordance");
  // the add affordance's face (input + button)
  assert.ok(detail.includes("add a step"), "the add-a-step input");
  assert.ok(detail.includes("add step"), "the add-a-step button");
  // every edit posts the whole list through the task patch surface
  assert.ok(detail.includes("patchTask"), "the whole-list patch call");
});

test("the emitted api.js patchTask carries risk and steps (LIA-741, LIA-718)", () => {
  const api = readFileSync(new URL("../dist/api.js", import.meta.url), "utf8");
  // the patchTask copy loop names both fields: the risk no-op (LIA-741)
  // is closed and the steps field (LIA-718) rides the same surface
  assert.ok(api.includes('"risk"'), "patchTask posts risk (the LIA-741 no-op is closed)");
  assert.ok(api.includes('"steps"'), "patchTask posts steps (the LIA-718 checklist)");
});
