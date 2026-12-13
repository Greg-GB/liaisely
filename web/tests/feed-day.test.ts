/**
 * The feed's day dividers + kind chips + zebra (LIA-868): the stream
 * gets anchors (a label row per UTC day), shape (the kind word rides
 * a pill) and cadence (the zebra "alt" mark). The day helpers are
 * pure and pinned on the EMITTED dist/feed.js, like the other
 * page-contract pins; the render wiring is pinned as emitted strings.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { feedDayKey, feedDayLabel } from "../dist/feed.js";

const feed = readFileSync(new URL("../dist/feed.js", import.meta.url), "utf8");

test("the day key is the UTC calendar day; an unparseable instant rides along", () => {
  assert.equal(feedDayKey("2026-12-10T23:59:59Z"), "2026-12-10");
  assert.equal(feedDayKey("2026-12-10T00:00:01Z"), "2026-12-10");
  // the same UTC day, two instants: one group, no divider between
  assert.equal(
    feedDayKey("2026-12-10T01:00:00Z"),
    feedDayKey("2026-12-10T18:00:00Z"),
  );
  // a boundary: the two instants land in different groups — exactly
  // one divider between them
  assert.notEqual(
    feedDayKey("2026-12-09T23:59:59Z"),
    feedDayKey("2026-12-10T00:00:00Z"),
  );
  // local-time drift never splits a UTC day (+09:00 pushes it back a day)
  assert.equal(feedDayKey("2026-12-10T04:30:00+09:00"), "2026-12-09");
  // an unparseable instant gets no day of its own
  assert.equal(feedDayKey("not-a-date"), "");
});

test("the divider label: today, yesterday, then a short month-day", () => {
  const now = Date.parse("2026-12-10T12:00:00Z");
  assert.equal(feedDayLabel("2026-12-10", now), "today");
  assert.equal(feedDayLabel("2026-12-09", now), "yesterday");
  assert.equal(feedDayLabel("2026-12-08", now), "Dec 8");
  assert.equal(feedDayLabel("2025-01-05", now), "Jan 5");
});

test("the feed wires dividers, zebra and the kind chip law (emitted dist)", () => {
  // a label row per day boundary, in display order — both sort orders
  // ride the same loop (the items list is the only input)
  assert.ok(
    feed.includes("feedDayLabel(day, nowMs)"),
    "the divider is labelled from the pure helper",
  );
  assert.ok(
    feed.includes('"ev-day"'),
    "the divider row carries its own class (the zebra does not count it)",
  );
  // the zebra: alternate DATA rows carry "alt" — dividers do not shift it
  assert.ok(
    feed.includes('row.classList.add("alt")'),
    "alternate rows carry the zebra mark",
  );
  // the kind chip: the hue law rides the pill, unchanged
  assert.ok(
    feed.includes("evKindClass(e.kind)"),
    "the kind class law is unchanged (the chip is its styling)",
  );
});