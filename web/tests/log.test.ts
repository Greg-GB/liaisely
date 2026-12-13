/**
 * Unit tests for the activity-log browser's format/wiring helpers
 * (LIA-448): the filter → parameters wiring (empties dropped, the
 * since/limit law), the events page law (next_cursor = last_seq, the
 * hasMore page-end detection), and the deterministic row cells.
 *
 * Runtime imports point at the EMITTED dist/ (the bytes the binary
 * serves — npm run build first); the type imports stay at src
 * (erased at runtime, checked by tsc).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import {
  logQuery,
  nextCursor,
  hasMore,
  eventRowCells,
  logRowOrder,
  pageSize,
  tailRead,
  prevPage,
  prevDepth,
  nextDepth,
  LOG_PAGE_SIZE_DEFAULT,
  LOG_KINDS,
  LOG_HEADERS,
} from "../dist/log.js";
import { FEED_HEADERS } from "../dist/feed.js";
import type { EventItem, EventsPage } from "../src/api.ts";

function event(p: Partial<EventItem>): EventItem {
  return {
    seq: 1,
    at: "2026-11-23T00:00:00Z",
    board: "default",
    kind: "task-moved",
    actor: "a1",
    data: {},
    ...p,
  };
}

// A chronological seq range as rows (the page's rows are the read's
// rows, oldest first).
function range(a: number, b: number): EventItem[] {
  const out: EventItem[] = [];
  for (let s = a; s <= b; s++) out.push(event({ seq: s }));
  return out;
}

test("logQuery: empty filters query nothing (the face reads '' as any)", () => {
  assert.deepEqual(logQuery({}), {});
});

test("logQuery: the filter wiring — kind/actor/task ride, empties dropped", () => {
  assert.deepEqual(
    logQuery({ kind: "claimed", actor: "", task: "LIA-1", board: "b", since: 4, limit: 50 }),
    { kind: "claimed", task: "LIA-1", board: "b", since: 4, limit: 50 },
  );
});

test("logQuery: the since/limit law — since 0 rides (seq > 0 = everything), limit 0 drops", () => {
  assert.deepEqual(logQuery({ since: 0 }), { since: 0 });
  assert.deepEqual(logQuery({ limit: 0 }), {});
  assert.deepEqual(logQuery({ since: -1, limit: -5 }), {});
  // logQuery passes any non-negative number through; the page's
  // readFilters is the integer gate (a DOM read, untested here — the
  // server re-validates both parameters anyway).
  assert.deepEqual(logQuery({ since: 3.5, limit: 4 }), { since: 3.5, limit: 4 });
});

test("nextCursor: the events snapshot law — the cursor is the page's LAST ROW's seq (last_seq is the global last)", () => {
  const page: EventsPage = { items: [event({ seq: 10 }), event({ seq: 11 })], last_seq: 42 };
  assert.equal(nextCursor(page), 11);
  // The engine returns seq > since, so a page never repeats its last row.
});

test("hasMore: a full page has a next only when the last row is not the global last", () => {
  const fullMore: EventsPage = { items: [event({ seq: 1 }), event({ seq: 2 })], last_seq: 42 };
  const fullDone: EventsPage = { items: [event({ seq: 41 }), event({ seq: 42 })], last_seq: 42 };
  const short: EventsPage = { items: [event({ seq: 1 })], last_seq: 42 };
  assert.equal(hasMore(fullMore, 2), true);
  assert.equal(hasMore(fullDone, 2), false);
  assert.equal(hasMore(short, 2), false);
  // No page size (limit 0) = no paging at all (the read returned
  // everything it had).
  assert.equal(hasMore(fullMore, 0), false);
});

test("eventRowCells: the deterministic cells — seq, at, kind, task, actor, extra", () => {
  assert.deepEqual(
    eventRowCells(event({ seq: 7, task: "LIA-3", data: { from: "ready", to: "in_progress" } })),
    ["7", "2026-11-23T00:00:00Z", "task-moved", "LIA-3", "a1", "ready -> in_progress"],
  );
});

test("eventRowCells: a board-level event reads — for its task; an unknown kind reads as nothing", () => {
  assert.deepEqual(
    eventRowCells(event({ seq: 2, kind: "workflow-set", task: undefined })),
    ["2", "2026-11-23T00:00:00Z", "workflow-set", "—", "a1", ""],
  );
});

/* The header-row law (LIA-567): both event views name every data
   column. The constants are the deterministic pin — the header rows
   render from them (the DOM layer is thin and untested through
   them, the way the row cells are pinned through eventRowCells). */

test("LOG_HEADERS: one named header per data column (the state-transition column is not empty)", () => {
  assert.equal(
    LOG_HEADERS.length,
    eventRowCells(event({})).length,
    "one header per data column",
  );
  for (const h of LOG_HEADERS)
    assert.ok(h.trim().length > 0, "no empty header: " + JSON.stringify(h));
  assert.equal(LOG_HEADERS[5], "detail", "the evExtra column carries a name");
});

test("FEED_HEADERS: every feed column is named, in the grid's order", () => {
  assert.deepEqual(FEED_HEADERS, ["seq", "time", "kind", "task", "actor"]);
});

test("LOG_KINDS: the datalist vocabulary mirrors the spec's kind enum (ceiling-reset in it)", () => {
  assert.ok(LOG_KINDS.length >= 30, "the kind vocabulary is the engine's, not a stub");
  assert.ok(LOG_KINDS.includes("claimed"), "the claim kind is a filterable suggestion");
  assert.ok(LOG_KINDS.includes("ceiling-reset"), "the LIA-449 kind is a filterable suggestion");
  assert.equal(new Set(LOG_KINDS).size, LOG_KINDS.length, "no duplicate kinds");
});

test("logRowOrder: newest first reverses the read's rows, oldest first keeps them (display only)", () => {
  const rows = range(1, 3);
  // Newest first (the page's default, LIA-544's display-only reversal):
  // the read's rows reversed.
  assert.deepEqual(logRowOrder(rows, true).map((e: EventItem) => e.seq), [3, 2, 1]);
  // Oldest first: the read's rows as they are.
  assert.deepEqual(logRowOrder(rows, false).map((e: EventItem) => e.seq), [1, 2, 3]);
  // Empty page: both orders empty.
  assert.deepEqual(logRowOrder([], true), []);
  assert.deepEqual(logRowOrder([], false), []);
  // The read's rows are not mutated (the flip works on a copy — the
  // paging law's cursor reads the page's last ROW's seq).
  assert.deepEqual(rows.map((e) => e.seq), [1, 2, 3]);
});

/* The tail-mode page law (LIA-544): the page opens at the newest events
   and pages back into history by the depth (the rows between the page's
   newest row and the tail of the filtered stream). */

test("pageSize: the limit input's window, else the face's MaxEventBatch", () => {
  assert.equal(LOG_PAGE_SIZE_DEFAULT, 200, "the engine's MaxEventBatch");
  assert.equal(pageSize(50), 50);
  assert.equal(pageSize(1), 1);
  // No page size named (empty input, a mistyped 0, a negative): the
  // face's own 0-cap applies — the same window both read forms get.
  assert.equal(pageSize(0), 200);
  assert.equal(pageSize(undefined), 200);
  assert.equal(pageSize(-3), 200);
});

test("tailRead: the read carries the current page plus one previous window", () => {
  // A fresh tail page (depth 0, 50 rows, page size 50): the read is the
  // last 100 events of the filtered stream.
  assert.deepEqual(tailRead(0, 50, 50), { tail: 100, limit: 100 });
  // One back-page (depth 50): the last 150.
  assert.deepEqual(tailRead(50, 50, 50), { tail: 150, limit: 150 });
  // A short current page (the head side) still asks the full window.
  assert.deepEqual(tailRead(0, 25, 50), { tail: 75, limit: 75 });
  // tail and limit ride the same value: the face's tail mode caps the
  // read at its limit, so a deep back-page sends the whole window.
  assert.equal(tailRead(150, 50, 50).limit, 250);
});

test("prevPage: the rows strictly before the current page, chronological", () => {
  // The read (the last 100 of a 5728-event stream) carries the current
  // page (the last 50 rows) plus the previous 50: the previous page is
  // the read's first 50 rows.
  assert.deepEqual(
    prevPage(range(5629, 5728), 0, 50).map((e: EventItem) => e.seq),
    range(5629, 5678).map((e) => e.seq),
  );
  // One step deeper (depth 50): the same slice law on the deeper read.
  assert.deepEqual(
    prevPage(range(5579, 5728), 50, 50).map((e: EventItem) => e.seq),
    range(5579, 5628).map((e) => e.seq),
  );
  // A short previous page (the head is close): the stream is 75 events
  // and the current page its last 50 — only 25 rows before it.
  assert.deepEqual(prevPage(range(1, 75), 0, 50).map((e: EventItem) => e.seq), range(1, 25).map((e) => e.seq));
  // The head of the (filtered) stream: the read reaches no further than
  // the current page's oldest row — empty, not an error (the filter law).
  assert.deepEqual(prevPage(range(1, 50), 0, 50), []);
  assert.deepEqual(prevPage(range(1, 60), 10, 50), []);
  assert.deepEqual(prevPage([], 0, 50), []);
});

test("prevDepth: the previous page sits one full page span older", () => {
  assert.equal(prevDepth(0, 50), 50);
  assert.equal(prevDepth(50, 50), 100);
  // A short current page moves the page a short span.
  assert.equal(prevDepth(0, 25), 25);
});

test("nextDepth: a forward read moves the page toward the tail", () => {
  // A full forward read of one window from the tail lands on the tail.
  assert.equal(nextDepth(50, 50), 0);
  // Two windows from the tail: one full read, one window left.
  assert.equal(nextDepth(100, 50), 50);
  // A short read (fewer events than the window) has arrived at the tail.
  assert.equal(nextDepth(3, 30), 0);
  assert.equal(nextDepth(55, 50), 5);
});

test("the depth round-trip: back-page then a full forward read", () => {
  // Fresh (depth 0) → back (depth + pageLen) → forward (a full read):
  // the page returns to the tail exactly.
  const L = 50;
  let depth = 0;
  depth = prevDepth(depth, L);
  assert.equal(depth, L);
  depth = nextDepth(depth, L);
  assert.equal(depth, 0);
  // Two back-pages and two forward reads, the same.
  depth = prevDepth(prevDepth(0, L), L);
  depth = nextDepth(nextDepth(depth, L), L);
  assert.equal(depth, 0);
});
