/**
 * The log's date-order toggle pin (LIA-648, the feed-sort idiom): the
 * log page carries the newest-first/oldest-first toggle — the label
 * states the CURRENT order, the title states what the click does
 * (LIA-402) — and the flip is display-only: the current page
 * re-renders in the other order while the paging law (the cursor walks
 * the seq space) and the caption are untouched. Pin on the EMITTED
 * dist/log.js, like the feed-new pin.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const log = readFileSync(new URL("../dist/log.js", import.meta.url), "utf8");

test("the log page carries the date-order toggle (the feed-sort idiom)", () => {
  assert.ok(
    log.includes('d.$("log-sort")'),
    "the toggle button lives in the log page (the log-head, like the feed's)",
  );
  assert.ok(
    log.includes('logDesc ? "newest first" : "oldest first"'),
    "the label states the CURRENT order, not an action (LIA-402)",
  );
  assert.ok(
    log.includes("click to show oldest first"),
    "the title states what the click does (LIA-402)",
  );
  assert.ok(
    log.includes("click to show newest first"),
    "the flip's other face states its click too",
  );
});

test("the flip is display-only: a re-render of the current page, no re-read (LIA-648)", () => {
  assert.ok(
    log.includes("logDesc = !logDesc"),
    "the click flips the display flag (plain page state, nothing persisted)",
  );
  assert.ok(
    log.includes("renderLogRows(d, currentRows)"),
    "the flip re-renders the page's OWN rows — no new events read (the paging law is untouched)",
  );
});
