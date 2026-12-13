/**
 * Unit tests for the due/age timeline's layout/format helpers
 * (LIA-447): the instant parsing, the row construction (the dueView
 * law: overdue only in flight), the lane order, the row order, the
 * axis window (the now-line is always inside), the position clamp,
 * and the axis ticks.
 *
 * Runtime imports point at the EMITTED dist/ (the bytes the binary
 * serves — npm run build first); the type imports stay at src
 * (erased at runtime, checked by tsc).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  ageText,
  axisLabels,
  fmtTick,
  frac,
  lanes,
  parseInstant,
  tickAnchors,
  rowFor,
  rowsInWindow,
  sortRows,
  timelineWindow,
  windowedAxis,
  windowedDone,
} from "../dist/timeline.js";
import type { TlRow, TlTask } from "../src/timeline.ts";

// Pinned instants (UTC): the whole suite is clock-free.
const T_CREATED = Date.parse("2026-11-20T10:00:00Z");
const T_UPDATED = Date.parse("2026-11-22T15:30:00Z");
const T_DUE = Date.parse("2026-11-21T09:00:00Z");
const NOW = Date.parse("2026-11-23T00:00:00Z");

function task(over: Partial<TlTask> = {}): TlTask {
  return {
    key: "LIA-10",
    title: "a row",
    status: "in_progress",
    assignee: "hermes",
    attention_reason: undefined,
    due: undefined,
    created_at: "2026-11-20T10:00:00Z",
    updated_at: "2026-11-22T15:30:00Z",
    ...over,
  };
}

test("parseInstant: ISO instant to ms; absent and garbage are null", () => {
  assert.equal(parseInstant("2026-11-20T10:00:00Z"), T_CREATED);
  assert.equal(parseInstant(undefined), null);
  assert.equal(parseInstant(null), null);
  assert.equal(parseInstant(""), null);
  assert.equal(parseInstant("garbage"), null);
});

test("ageText: past instants read past, future instants read future", () => {
  assert.equal(ageText(NOW - 45_000, NOW), "45s ago");
  assert.equal(ageText(NOW - 120_000, NOW), "2m ago");
  assert.equal(ageText(NOW - 2 * 3_600_000, NOW), "2h ago");
  assert.equal(ageText(NOW - 4 * 86_400_000, NOW), "4d ago");
  assert.equal(ageText(NOW + 5 * 60_000, NOW), "5m in");
});

test("fmtTick: compact UTC label", () => {
  assert.equal(fmtTick(Date.parse("2026-11-20T10:05:00Z")), "11-20 10:05");
  assert.equal(fmtTick(Date.parse("2026-01-02T03:04:00Z")), "01-02 03:04");
});

test("rowFor: the full row, the dueView law, and the lane default", () => {
  const r = rowFor(
    task({ due: "2026-11-21T09:00:00Z", attention_reason: "stale in progress" }),
    NOW,
    true,
  );
  assert.deepEqual(r, {
    lane: "hermes",
    key: "LIA-10",
    title: "a row",
    status: "in_progress",
    created: T_CREATED,
    updated: T_UPDATED,
    due: { at: T_DUE, text: "2026-11-21", overdue: true },
    attention: "stale in progress",
  });
  // Same data, the row not in flight: the due chip is not overdue.
  const quiet = rowFor(task({ due: "2026-11-21T09:00:00Z" }), NOW, false);
  assert.ok(quiet);
  assert.ok(quiet.due);
  assert.equal(quiet.due.overdue, false);
  // A due in the future is never overdue, even in flight.
  const future = rowFor(task({ due: "2027-01-01T00:00:00Z" }), NOW, true);
  assert.ok(future);
  assert.ok(future.due);
  assert.equal(future.due.overdue, false);
  // Unassigned rows take the catch-all lane; empty marks are null.
  const anon = rowFor(task({ assignee: "", attention_reason: "" }), NOW, true);
  assert.ok(anon);
  assert.equal(anon.lane, "—");
  assert.equal(anon.attention, null);
  assert.equal(anon.due, null);
});

test("rowFor: an unplaceable row (no usable created instant) is null", () => {
  assert.equal(rowFor(task({ created_at: undefined }), NOW, true), null);
  assert.equal(rowFor(task({ created_at: "garbage" }), NOW, true), null);
});

test("lanes: agent names ascending, the unassigned lane last", () => {
  const mk = (lane: string) => ({ lane, key: "k", title: "t", status: "s", created: 1, updated: null, due: null, attention: null });
  assert.deepEqual(lanes([mk("b"), mk("a"), mk("b"), mk("—"), mk("a")]), ["a", "b", "—"]);
  assert.deepEqual(lanes([mk("b"), mk("a")]), ["a", "b"]);
  assert.deepEqual(lanes([]), []);
});

test("sortRows: created ascending, the key breaks same-instant ties", () => {
  const mk = (key: string, created: number) => ({ lane: "a", key, title: "t", status: "s", created, updated: null, due: null, attention: null });
  const rows = [mk("LIA-3", T_CREATED), mk("LIA-1", T_CREATED), mk("LIA-2", T_CREATED - 1)];
  assert.deepEqual(sortRows(rows).map((r) => r.key), ["LIA-2", "LIA-1", "LIA-3"]);
  // The input is not reordered in place.
  assert.deepEqual(rows.map((r) => r.key), ["LIA-3", "LIA-1", "LIA-2"]);
});

test("timelineWindow: every placed instant and now sit inside the span", () => {
  const a = rowFor(
    task({
      created_at: "2026-11-18T00:00:00Z",
      updated_at: "2026-11-19T00:00:00Z",
      due: "2026-11-25T00:00:00Z",
    }),
    NOW,
    true,
  );
  const [t0, t1] = timelineWindow([a], NOW);
  assert.equal(t0, Date.parse("2026-11-18T00:00:00Z"), "t0 is the oldest created");
  assert.equal(t1, Date.parse("2026-11-25T00:00:00Z"), "t1 is the latest instant");
  assert.ok(t0 <= NOW && t1 >= NOW, "now is inside the span");
});

test("timelineWindow: now before every placed instant — now anchors t0", () => {
  const r = rowFor(task({ created_at: "2026-11-24T00:00:00Z", updated_at: "2026-11-24T06:00:00Z" }), NOW, true);
  const [t0, t1] = timelineWindow([r], NOW);
  assert.equal(t0, NOW, "t0 is now — the oldest created is in the future");
  assert.equal(t1, Date.parse("2026-11-24T06:00:00Z"), "t1 is the latest instant");
});

test("timelineWindow: no rows — a one-minute window at now", () => {
  const [t0, t1] = timelineWindow([], NOW);
  assert.equal(t0, NOW);
  assert.equal(t1, NOW + 60_000);
});

test("timelineWindow: a degenerate single instant is widened, not zero", () => {
  const [t0, t1] = timelineWindow(
    [{ lane: "a", key: "k", title: "t", status: "s", created: NOW, updated: NOW, due: { at: NOW, text: "x", overdue: false }, attention: null }],
    NOW,
  );
  assert.equal(t0, NOW);
  assert.equal(t1, NOW + 60_000);
});

test("frac: the axis position clamps to 0..1 and degenerates to 0", () => {
  assert.equal(frac(50, 0, 100), 0.5);
  assert.equal(frac(-10, 0, 100), 0);
  assert.equal(frac(110, 0, 100), 1);
  assert.equal(frac(5, 100, 100), 0);
});

test("axisLabels: even fracs, UTC labels, the degenerate n", () => {
  const t0 = Date.parse("2026-11-20T00:00:00Z");
  const t1 = Date.parse("2026-11-20T04:00:00Z");
  const l = axisLabels(t0, t1, 5);
  assert.deepEqual(l.map((x) => x.frac), [0, 0.25, 0.5, 0.75, 1]);
  assert.equal(l[0].text, fmtTick(t0));
  assert.equal(l[4].text, fmtTick(t1));
  assert.equal(l[2].text, fmtTick(t0 + (t1 - t0) * 0.5));
  assert.deepEqual(axisLabels(t0, t1, 1).map((x) => x.frac), [0]);
  assert.deepEqual(axisLabels(t0, t1, 0), []);
});

test("tickAnchors: end ticks edge-anchored, middle ticks centered (LIA-571)", () => {
  assert.deepEqual(tickAnchors(5), ["start", "center", "center", "center", "end"]);
  assert.deepEqual(tickAnchors(2), ["start", "end"]);
  assert.deepEqual(tickAnchors(1), ["start"]);
  assert.deepEqual(tickAnchors(0), []);
});
/* The window law (LIA-545): the rollups tab's presets bound the rows
   and the axis to a window start; "all" (a null start) is today's law
   exactly. A row is in the window when ANY placed instant (created,
   updated, or due) is at or after the start. */

function row(over: Partial<TlRow> = {}): TlRow {
  return {
    lane: "hermes",
    key: "LIA-10",
    title: "a row",
    status: "in_progress",
    created: T_CREATED,
    updated: T_UPDATED,
    due: { at: T_DUE, text: "2026-11-21", overdue: false },
    attention: null,
    ...over,
  };
}

test("rowsInWindow: null start keeps every row (the all law)", () => {
  const rows = [row(), row({ key: "LIA-11", lane: "a" })];
  assert.deepEqual(rowsInWindow(rows, null), rows);
});

test("rowsInWindow: in when ANY placed instant is at or after the start", () => {
  // Only the updated instant is inside (created Nov 20 and due Nov 21
  // are before; the updated Nov 22 15:30 is after).
  assert.equal(rowsInWindow([row({ key: "LIA-20" })], NOW - 36 * 3_600_000).length, 1);
  // Only a DUE is inside: created before the start, no update.
  const byDue = row({ key: "LIA-21", updated: null, due: { at: NOW - 3_600_000, text: "x", overdue: false } });
  assert.equal(rowsInWindow([byDue], NOW - 6 * 3_600_000).length, 1);
  // Only the created anchor is inside.
  const byCreated = row({ key: "LIA-22", updated: null, due: null, created: NOW - 3_600_000 });
  assert.equal(rowsInWindow([byCreated], NOW - 6 * 3_600_000).length, 1);
  // An instant exactly at the start is in ("at or after").
  const atStart = row({ key: "LIA-23", updated: null, due: null, created: NOW - 6 * 3_600_000 });
  assert.equal(rowsInWindow([atStart], NOW - 6 * 3_600_000).length, 1);
});

test("rowsInWindow: out when every placed instant is before the start", () => {
  // created Nov 20, updated Nov 22 15:30, due Nov 21 09:00 — all before
  // NOW-3h (Nov 22 21:00).
  assert.equal(rowsInWindow([row({ key: "LIA-30" })], NOW - 3_600_000).length, 0);
  assert.deepEqual(rowsInWindow([], NOW - 3_600_000), []);
});

test("windowedAxis: null start is the timelineWindow law exactly", () => {
  const rows = [row(), row({ key: "LIA-40", lane: "a", created: NOW - 1000 })];
  assert.deepEqual(windowedAxis(rows, null, NOW), timelineWindow(rows, NOW));
});

test("windowedAxis: the bounded window spans start to the latest placed instant or now", () => {
  const start = NOW - 24 * 3_600_000;
  // A future DUE is the latest placed instant: the axis reaches it and
  // the now-line stays inside.
  const fut = row({ key: "LIA-50", created: NOW - 5_000, updated: null, due: { at: NOW + 3_600_000, text: "x", overdue: false } });
  assert.deepEqual(windowedAxis([fut], start, NOW), [start, NOW + 3_600_000]);
  // Every placed instant is before now: the axis ends at now.
  const past = row({ key: "LIA-51", created: NOW - 5_000_000, updated: NOW - 4_000_000, due: null });
  assert.deepEqual(windowedAxis([past], start, NOW), [start, NOW]);
  // No rows in the window: the axis still spans the window, ending at now.
  assert.deepEqual(windowedAxis([], start, NOW), [start, NOW]);
  // The guard keeps the span positive for a start past now (the pure
  // contract; a preset's start is always at or before now).
  assert.deepEqual(windowedAxis([], NOW + 1000, NOW), [NOW + 1000, NOW + 1000 + 60_000]);
});

// windowedDone (LIA-635): the board view's per-agent done count under
// the window. The fixture is the three fields the count reads.
const END = new Set(["done", "cancelled"]);
function doneRow(
  over: Partial<{ status: string; updated_by: string; updated_at: string }> = {},
) {
  return { status: "done", updated_by: "hermes", updated_at: "2026-11-22T15:30:00Z", ...over };
}

test("windowedDone: null start is all time, credited to the completing agent", () => {
  assert.deepEqual(
    windowedDone(
      [
        doneRow(),
        doneRow({ status: "cancelled", updated_by: "opencode" }),
        doneRow({ status: "in_progress", updated_by: "greg-gb" }), // not an end role
        doneRow({ status: "done", updated_by: "" }), // no attribution
      ],
      END,
      null,
    ),
    { hermes: 1, opencode: 1 },
  );
});

test("windowedDone: the bounded window counts rows whose last change is at or after the start", () => {
  const start = Date.parse("2026-11-22T00:00:00Z");
  assert.deepEqual(
    windowedDone(
      [
        doneRow({ status: "done", updated_by: "hermes", updated_at: "2026-11-21T12:00:00Z" }), // before the window
        doneRow({ status: "done", updated_by: "hermes", updated_at: "2026-11-22T00:00:00Z" }), // exactly at the start
        doneRow({ status: "done", updated_by: "opencode", updated_at: "2026-11-22T15:30:00Z" }), // inside
      ],
      END,
      start,
    ),
    { hermes: 1, opencode: 1 },
  );
});

test("windowedDone: no rows in the window reads zero for every agent", () => {
  assert.deepEqual(
    windowedDone(
      [doneRow({ status: "done", updated_by: "hermes", updated_at: "2020-01-01T00:00:00Z" })],
      END,
      NOW,
    ),
    {},
  );
});

test("the timeline row label carries the full title in its tooltip (LIA-903)", () => {
  // The label column ellipsizes a long title; the tooltip carries the
  // full text — the same law as the board cards and the overview cells
  // (LIA-565). The pin reads the emitted bytes, like every runtime
  // import in this file.
  const tl = readFileSync(new URL("../dist/timeline.js", import.meta.url), "utf8");
  assert.ok(tl.includes("k.title = "), "the row label carries a title attribute");
  assert.ok(
    tl.includes('r.key + " · " + r.title'),
    "the tooltip carries the full key · title text",
  );
});
