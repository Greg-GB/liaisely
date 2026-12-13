/**
 * The assignee-lens pin (LIA-700): the board's per-agent filter. Selecting
 * an agent shows only that agent's rows across the columns; an empty
 * selection is the whole board. The filter is client-side (assignee is on
 * every row — no new route); filterByAssignee is the pure predicate (board.ts,
 * the view's pure display laws). Pin on the EMITTED dist/board.js, like the
 * other pure-helper pins.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { filterByAssignee } from "../dist/board.js";

const tasks = [
  { key: "T-1", status: "ready", title: "a", assignee: "pi" },
  { key: "T-2", status: "in_progress", title: "b", assignee: "opencode" },
  { key: "T-3", status: "ready", title: "c", assignee: "pi" },
  { key: "T-4", status: "blocked", title: "d", assignee: "" },
] as any[];

test("filterByAssignee: an empty selection is the whole board", () => {
  assert.deepEqual(
    filterByAssignee(tasks, "").map((t: any) => t.key),
    ["T-1", "T-2", "T-3", "T-4"],
  );
});

test("filterByAssignee: a selected agent shows only its own rows", () => {
  assert.deepEqual(
    filterByAssignee(tasks, "pi").map((t: any) => t.key),
    ["T-1", "T-3"],
  );
  assert.deepEqual(
    filterByAssignee(tasks, "opencode").map((t: any) => t.key),
    ["T-2"],
  );
});

test("filterByAssignee: an agent with no rows yields none", () => {
  assert.deepEqual(filterByAssignee(tasks, "nobody"), []);
});
