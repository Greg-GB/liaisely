/**
 * The board window lens pin (LIA-649): the window is a lens on the done
 * archive — the end-role columns list only the rows that reached the
 * end role within the window, the per-agent done counts read the same
 * predicate (one law, two faces), and present-tense rows are never
 * lensed. On the EMITTED dist/ (npm run build first), like the other
 * module pins:
 *
 * - the "all" window (null start) lenses nothing, whatever the role;
 * - present-tense roles are never lensed, window or no window;
 * - the end role lenses on the terminal move (updated_at): the rows at
 *   or after the window's start stay, the rest go — the edge is
 *   inclusive (a row exactly at the start is kept);
 * - the input is not mutated (a new array comes back);
 * - the parity: for one agent, the rows lensedRows keeps are exactly
 *   the rows windowedDone (timeline.js) counts — the two faces of one
 *   law agree on every window, including "all".
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { lensedRows } from "../dist/board-window.js";
import { windowedDone } from "../dist/timeline.js";

const h = 3600 * 1000;
const NOW = Date.parse("2026-12-02T00:00:00Z");

// A mixed-age end-role list for one agent: the timestamps are the
// terminal moves (done is terminal — updated_at IS the completion
// instant). A-3 is a cancelled row: the lens keys on the end ROLE, not
// on which end key, exactly as the column's status group does.
const rows = [
  { key: "A-1", status: "done", updated_by: "agent", updated_at: new Date(NOW - 1 * h).toISOString() },
  { key: "A-2", status: "done", updated_by: "agent", updated_at: new Date(NOW - 48 * h).toISOString() },
  { key: "A-3", status: "cancelled", updated_by: "agent", updated_at: new Date(NOW - 300 * h).toISOString() },
  { key: "A-4", status: "done", updated_by: "agent", updated_at: new Date(NOW - 800 * h).toISOString() },
];

const keys = (list: { key: string }[]): string[] => list.map((r) => r.key);

test("the 'all' window (null start) lenses nothing, whatever the role", () => {
  for (const role of ["end", "active", "ready", "start", "blocked", "review"]) {
    assert.deepEqual(
      keys(lensedRows(rows, role, null)),
      keys(rows),
      `role ${role} must be untouched by the 'all' window`,
    );
  }
});

test("present-tense roles are never lensed, window or no window", () => {
  for (const startMs of [NOW - 24 * h, NOW - 168 * h, NOW - 720 * h]) {
    for (const role of ["active", "ready", "start", "blocked", "review"]) {
      assert.deepEqual(
        keys(lensedRows(rows, role, startMs)),
        keys(rows),
        `role ${role} must never be lensed (windowing a present-tense row misreports the board)`,
      );
    }
  }
});

test("the end role lenses on the terminal move, edge inclusive", () => {
  assert.deepEqual(keys(lensedRows(rows, "end", NOW - 24 * h)), ["A-1"]);
  assert.deepEqual(keys(lensedRows(rows, "end", NOW - 72 * h)), ["A-1", "A-2"]);
  assert.deepEqual(keys(lensedRows(rows, "end", NOW - 168 * h)), ["A-1", "A-2"]);
  // 30d drops A-4 (800h = 33.3d) but keeps A-3 (300h, the cancelled row)
  assert.deepEqual(keys(lensedRows(rows, "end", NOW - 720 * h)), ["A-1", "A-2", "A-3"]);
  // A-4 sits exactly at this window's start: the edge is inclusive
  assert.deepEqual(keys(lensedRows(rows, "end", NOW - 800 * h)), ["A-1", "A-2", "A-3", "A-4"]);
});

test("the input is not mutated", () => {
  const input = [...rows];
  lensedRows(input, "end", NOW - 24 * h);
  assert.deepEqual(input, rows);
});

test("parity with windowedDone: the two faces keep the same rows (LIA-649, LIA-635)", () => {
  const windows: [string, number | null][] = [
    ["24h", NOW - 24 * h],
    ["7d", NOW - 168 * h],
    ["30d", NOW - 720 * h],
    ["all", null],
  ];
  for (const [label, startMs] of windows) {
    const kept = lensedRows(rows, "end", startMs);
    // The dist import infers `{}` for windowedDone's result (no
    // declarations are emitted) — name the shape the law gives it.
    const counted: Record<string, number> = windowedDone(
      rows,
      new Set(["done", "cancelled"]),
      startMs,
    );
    assert.equal(
      counted["agent"],
      kept.length,
      `window ${label}: the column lens and the per-agent done count must keep the same rows`,
    );
  }
});
