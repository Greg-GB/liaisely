/**
 * Unit tests for the cross-board overview's layout/format helpers
 * (LIA-453): the per-board rows, the status count line, the task
 * row cells (the board tag first), and the skipped-boards line (the
 * LIA-347 reachability law: a locked-out board is named, not silent).
 *
 * Runtime imports point at the EMITTED dist/ (the bytes the binary
 * serves — npm run build first); the type imports stay at src
 * (erased at runtime, checked by tsc).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  boardLines,
  skippedLine,
  statusCounts,
  taskRowCells,
  orderByBoardKey,
  orderByUpdated,
  sortTasks,
} from "../dist/overview.js";
import type { Stats, Task } from "../src/api.ts";

function stats(boards: Stats["boards"], skipped?: string[]): Stats {
  return {
    by_status: { ready: 2, in_progress: 1, done: 5 },
    blocked_oldest: null,
    by_agent: {},
    last_seq: 9,
    uptime_s: 60,
    boards,
    skipped,
  } as Stats;
}

test("boardLines: server order kept, attention defaults to empty", () => {
  const s = boardLines(
    stats([
      { board: "a", attention: ["LIA-1"] },
      { board: "b", attention: [] },
      { board: "c", attention: undefined as unknown as string[] },
    ]),
  );
  assert.deepEqual(s, [
    { board: "a", attention: ["LIA-1"] },
    { board: "b", attention: [] },
    { board: "c", attention: [] },
  ]);
  // absent boards (the single-board shape) → no rows.
  assert.deepEqual(boardLines(stats(undefined)), []);
});

test("statusCounts: status ascending, zeros kept", () => {
  assert.deepEqual(statusCounts({ done: 5, ready: 2, in_progress: 0 }), [
    "done 5",
    "in_progress 0",
    "ready 2",
  ]);
  assert.deepEqual(statusCounts({}), []);
});

function task(over: Partial<Task>): Task {
  return {
    id: 1,
    key: "LIA-9",
    board: "b2",
    title: "a task",
    description: "",
    status: "ready",
    priority: 2,
    assignee: "",
    reviewer: "",
    labels: [],
    parent: null,
    blocked_by: [],
    claim_expires_at: null,
    updated_at: "2026-01-01T00:00:00Z",
    ...over,
  } as Task;
}

test("taskRowCells: the board tag leads, the empty assignee is the dash", () => {
  assert.deepEqual(
    taskRowCells(task({ board: "b2", key: "LIA-9", title: "a task", status: "ready", assignee: "" })),
    ["b2", "LIA-9", "a task", "ready", "—"],
  );
  assert.deepEqual(
    taskRowCells(task({ board: "a", key: "LIA-1", title: "t", status: "done", assignee: "hermes" })),
    ["a", "LIA-1", "t", "done", "hermes"],
  );
});

test("orderByBoardKey: the board is the primary axis, the key the tie-break (LIA-648)", () => {
  // A flat seq mix across boards (the API's order): one board's rows sit
  // together, the key orders within a board (plain string order, the
  // timeline's key compare).
  const mixed = [
    task({ board: "b", key: "LIA-2" }),
    task({ board: "a", key: "LIA-9" }),
    task({ board: "b", key: "LIA-1" }),
    task({ board: "a", key: "LIA-3" }),
  ];
  assert.deepEqual(
    orderByBoardKey(mixed).map((t: Task) => t.board + "/" + t.key),
    ["a/LIA-3", "a/LIA-9", "b/LIA-1", "b/LIA-2"],
  );
  // The API's rows are not mutated (the sort works on a copy).
  assert.deepEqual(
    mixed.map((t) => t.key),
    ["LIA-2", "LIA-9", "LIA-1", "LIA-3"],
  );
  // Empty table: empty.
  assert.deepEqual(orderByBoardKey([]), []);
});

test("orderByUpdated: most-recent-first, the LIA-648 order as tie-break (LIA-690)", () => {
  // Distinct timestamps: the most recently updated row leads.
  const byTime = [
    task({ board: "a", key: "LIA-1", updated_at: "2026-12-03T17:00:00Z" }),
    task({ board: "b", key: "LIA-5", updated_at: "2026-12-03T19:00:00Z" }),
    task({ board: "c", key: "LIA-2", updated_at: "2026-12-03T18:00:00Z" }),
  ];
  assert.deepEqual(
    orderByUpdated(byTime).map((t: Task) => t.board + "/" + t.key),
    ["b/LIA-5", "c/LIA-2", "a/LIA-1"],
  );
  // Equal timestamps: the tie-break is the LIA-648 order (board asc, key asc).
  const tied = [
    task({ board: "b", key: "LIA-2", updated_at: "2026-12-03T18:00:00Z" }),
    task({ board: "a", key: "LIA-9", updated_at: "2026-12-03T18:00:00Z" }),
    task({ board: "b", key: "LIA-1", updated_at: "2026-12-03T18:00:00Z" }),
    task({ board: "a", key: "LIA-3", updated_at: "2026-12-03T18:00:00Z" }),
  ];
  assert.deepEqual(
    orderByUpdated(tied).map((t: Task) => t.board + "/" + t.key),
    ["a/LIA-3", "a/LIA-9", "b/LIA-1", "b/LIA-2"],
  );
  // A missing / unparsable timestamp sorts as the oldest (epoch 0).
  const withMissing = [
    task({ board: "a", key: "LIA-1", updated_at: "2026-12-03T18:00:00Z" }),
    task({ board: "b", key: "LIA-2", updated_at: "" }),
  ];
  assert.deepEqual(
    orderByUpdated(withMissing).map((t: Task) => t.key),
    ["LIA-1", "LIA-2"],
  );
  // The API's rows are not mutated (the sort works on a copy).
  const orig = [
    task({ board: "a", key: "LIA-1", updated_at: "2026-12-03T17:00:00Z" }),
    task({ board: "b", key: "LIA-5", updated_at: "2026-12-03T19:00:00Z" }),
  ];
  orderByUpdated(orig);
  assert.deepEqual(
    orig.map((t) => t.key),
    ["LIA-1", "LIA-5"],
  );
  // Empty / single: empty / the one row.
  assert.deepEqual(orderByUpdated([]), []);
  assert.deepEqual(orderByUpdated([task({})]), [task({})]);
});

test("sortTasks: the mode dispatcher (newest → updated, board → LIA-648)", () => {
  const mixed = [
    task({ board: "b", key: "LIA-2", updated_at: "2026-12-03T19:00:00Z" }),
    task({ board: "a", key: "LIA-9", updated_at: "2026-12-03T17:00:00Z" }),
    task({ board: "b", key: "LIA-1", updated_at: "2026-12-03T18:00:00Z" }),
    task({ board: "a", key: "LIA-3", updated_at: "2026-12-03T16:00:00Z" }),
  ];
  // "newest": most recently updated first (b/LIA-2, then b/LIA-1, then a/LIA-9, then a/LIA-3).
  assert.deepEqual(
    sortTasks(mixed, "newest").map((t: Task) => t.board + "/" + t.key),
    ["b/LIA-2", "b/LIA-1", "a/LIA-9", "a/LIA-3"],
  );
  // "board": the LIA-648 order (board asc, key asc) — unchanged by the dispatcher.
  assert.deepEqual(
    sortTasks(mixed, "board").map((t: Task) => t.board + "/" + t.key),
    ["a/LIA-3", "a/LIA-9", "b/LIA-1", "b/LIA-2"],
  );
  // The dispatcher delegates: each mode equals its own pure helper.
  assert.deepEqual(sortTasks(mixed, "newest"), orderByUpdated(mixed));
  assert.deepEqual(sortTasks(mixed, "board"), orderByBoardKey(mixed));
});

test("skippedLine: the locked-out boards are named, sorted", () => {
  assert.equal(skippedLine(stats(undefined, ["zeta", "alpha"])), "unreachable boards: alpha, zeta");
  assert.equal(skippedLine(stats(undefined)), null);
  assert.equal(skippedLine(stats(undefined, [])), null);
});

// LIA-924: the overview's task rows pack per-row — flex rows (the feed's
// pattern), a title track that packs to its text, and a trailing spacer
// that absorbs the panel's slack, so status and assignee sit beside the
// title text. The pins sit on the EMITTED dist/ (the exact bytes the
// binary serves — npm run build first), like the other dist pins.
test("the overview rows pack per-row with a trailing spacer (emitted dist)", () => {
  const overview = readFileSync(new URL("../dist/overview.js", import.meta.url), "utf8");
  // the rows are flex divs carrying the row + click classes
  assert.ok(
    overview.includes('"ov-trow ov-click"'),
    "the rows must be flex divs (ov-trow ov-click)",
  );
  // the spacer cell follows the five data cells in every row
  assert.ok(
    overview.includes('d.el("div", null, "ov-spacer")'),
    "every row must carry the spacer cell",
  );
  // the header names the fixed-position columns (status/assignee carry
  // their meaning in the row's values and cannot align across rows)
  assert.ok(
    overview.includes('["board", "key", "title"]'),
    "the header must name board, key, title",
  );
  // every cell keeps its tooltip — the LIA-565 ellipsis+tooltip law
  assert.ok(
    overview.includes("cell.title = cells[i]"),
    "every cell must carry its full text as the tooltip",
  );
  // the rows stay keyboard-activatable (LIA-645)
  assert.ok(overview.includes("makeInteractive("), "the rows must stay keyboard-activatable");
  // the five data columns are untouched: taskRowCells still returns five.
  assert.deepEqual(
    taskRowCells(task({ board: "b", key: "K", title: "t", status: "ready", assignee: "" })),
    ["b", "K", "t", "ready", "—"],
  );
  // the table era is over: no table construction may survive
  assert.ok(!overview.includes('"ov-table"'), "the overview must not build an .ov-table anymore");
});
