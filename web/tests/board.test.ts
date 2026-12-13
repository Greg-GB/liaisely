/**
 * The board display-law pin (LIA-650): the board view reads work first —
 * the non-end-role columns (the working board) in workflow order, then
 * the archive (the end-role columns) in workflow order. The workflow
 * array is the state machine's definition, not a reading order; the
 * view supplies the order. On the EMITTED dist/ (npm run build first),
 * like the other module pins:
 *
 * - the owner's 7-status workflow (backlog, ready, in_progress, review,
 *   done, blocked, cancelled — the stored order) reads as
 *   backlog, ready, in_progress, review, blocked, done, cancelled;
 * - blocked (present-tense: the owner's action queue) reads ahead of
 *   done (the archive);
 * - an all-present-tense workflow is unchanged (the law only moves the
 *   archive to the end);
 * - the input is not mutated (a new array comes back).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { displayOrder } from "../dist/board.js";
import type { Status } from "../src/api.ts";

// The stored workflow of the owner's board (LIA-632's board): the
// archive (done, cancelled) sits in the MIDDLE of the stored array —
// done before blocked — which is the shape the law reorders.
const wf: Status[] = [
  { key: "backlog", label: "Backlog", role: "start" },
  { key: "ready", label: "Ready", role: "ready" },
  { key: "in_progress", label: "In Progress", role: "active" },
  { key: "review", label: "Review", role: "review" },
  { key: "done", label: "Done", role: "end" },
  { key: "blocked", label: "Blocked", role: "blocked" },
  { key: "cancelled", label: "Cancelled", role: "end" },
];

const keys = (list: Status[]): string[] => list.map((s) => s.key);

test("the working board reads first, the archive last (LIA-650)", () => {
  assert.deepEqual(keys(displayOrder(wf)), [
    "backlog",
    "ready",
    "in_progress",
    "review",
    "blocked",
    "done",
    "cancelled",
  ]);
});

test("blocked (present-tense) reads ahead of done (the archive)", () => {
  const order = keys(displayOrder(wf));
  assert.ok(
    order.indexOf("blocked") < order.indexOf("done"),
    "the owner's action queue must not read behind the done archive",
  );
});

test("an all-present-tense workflow is unchanged", () => {
  const present = wf.filter((s) => s.role !== "end");
  assert.deepEqual(keys(displayOrder(present)), keys(present));
});

test("an all-end-role workflow is unchanged (nothing to move)", () => {
  const end = wf.filter((s) => s.role === "end");
  assert.deepEqual(keys(displayOrder(end)), keys(end));
});

test("the input is not mutated", () => {
  const input = [...wf];
  displayOrder(input);
  assert.deepEqual(input, wf);
});
