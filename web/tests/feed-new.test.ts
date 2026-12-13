/**
 * The feed "n new" chip pin (LIA-647): in oldest-first order, new
 * events land at the BOTTOM of the feed — off-screen, with no
 * indication anything arrived (newest-first shows them at the top for
 * free). The chip counts the arrivals — only in oldest-first order
 * and only while the reader is not at the bottom — and clears on a
 * click (which scrolls to the bottom), on a manual scroll to the
 * bottom, and the moment the order flips back to newest-first. Pin on
 * the EMITTED dist/feed.js, like the other page-contract pins.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const feed = readFileSync(new URL("../dist/feed.js", import.meta.url), "utf8");

test("an arrival is counted only in oldest-first, only off the bottom (LIA-647)", () => {
  assert.ok(
    feed.includes("!d.state.feedDesc && !feedAtBottom(d)"),
    "the count must be oldest-first AND not-at-the-bottom — newest-first shows at the top for free, an at-bottom reader already sees the row",
  );
  assert.ok(
    feed.includes("d.state.feedNew += events.length"),
    "each unseen arrival increments the count",
  );
  assert.ok(
    feed.includes("AT_BOTTOM_PX"),
    "the 'at the bottom' test must be a small threshold, not exact equality",
  );
});

test("the chip shows its count only in oldest-first with unseen arrivals (LIA-647)", () => {
  assert.ok(
    feed.includes("!d.state.feedDesc && d.state.feedNew > 0"),
    "the chip must never show in newest-first order",
  );
  assert.ok(
    feed.includes('d.state.feedNew + " new ↓"'),
    "the chip names how many arrived",
  );
});

test("the count clears on a chip click and on a scroll to the bottom (LIA-647)", () => {
  assert.ok(
    feed.includes("feed.scrollTop = feed.scrollHeight"),
    "a chip click must scroll the feed to the bottom",
  );
  assert.ok(
    feed.includes('addEventListener("scroll"'),
    "a manual scroll to the bottom must clear the count",
  );
  assert.ok(
    feed.includes("d.state.feedNew = 0"),
    "the count must be resettable (click, scroll, board change, order flip)",
  );
});
