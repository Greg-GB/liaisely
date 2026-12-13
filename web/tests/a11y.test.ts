/**
 * The a11y pin (LIA-645): the board page's interactive rows are
 * keyboard-accessible, and the detail overlay manages focus. The pins,
 * on the EMITTED dist/ (npm run build first), like the other main.js
 * pins (token-hint.test.ts, url-token.test.ts):
 *
 * - makeInteractive (the shared row helper) gives a row what a button
 *   has: a focus stop (tabindex=0), a role, a name, and Enter/Space
 *   activation with Space preventDefault'd (activation must not scroll);
 * - every row surface uses it: the board cards, the feed rows, the log
 *   rows, the timeline rows, the attention rows, the overview task rows;
 * - the overlay takes focus in (the close button; the new-task form
 *   moves it to its title field), traps Tab/Shift+Tab inside the
 *   panel, and restores focus to the opener on close.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const read = (p: string) =>
  readFileSync(new URL(`../dist/${p}`, import.meta.url), "utf8");

const a11y = read("a11y.js");
const main = read("main.js");

test("makeInteractive gives a row what a button has (LIA-645)", () => {
  assert.ok(
    a11y.includes("tabIndex = 0"),
    "the row must be a focus stop",
  );
  assert.ok(
    a11y.includes('setAttribute("role", "button")'),
    "the row must announce itself as a button to a screen reader",
  );
  assert.ok(
    a11y.includes('setAttribute("aria-label", label)'),
    "the row must carry its name",
  );
  assert.ok(
    a11y.includes('e.key === "Enter" || e.key === " "'),
    "Enter and Space must both activate the row",
  );
  assert.ok(
    a11y.includes("e.preventDefault()"),
    "Space must not scroll the page on activation",
  );
});

test("every row surface is keyboard-activatable (LIA-645)", () => {
  for (const f of ["main.js", "feed.js", "log.js", "timeline.js", "attention.js", "overview.js", "documents.js"]) {
    assert.ok(
      read(f).includes("makeInteractive("),
      `${f} must wire its rows through makeInteractive`,
    );
  }
});

test("the overlay takes focus in and restores it out (LIA-645)", () => {
  assert.ok(
    main.includes('overlay-close").focus()'),
    "opening the overlay must move focus into the panel (the close button)",
  );
  assert.ok(
    main.includes("opener.focus()"),
    "closing the overlay must restore focus to the element that opened it",
  );
  assert.ok(
    main.includes("document.contains(opener)"),
    "the restore must be guarded — a re-rendered opener is not focused",
  );
});

test("Tab cycles inside the open overlay (LIA-645)", () => {
  assert.ok(
    main.includes('ov.addEventListener("keydown"'),
    "the overlay must own a keydown handler for the trap",
  );
  assert.ok(
    main.includes('e.key !== "Tab"'),
    "the trap acts on Tab",
  );
  assert.ok(
    main.includes("e.shiftKey"),
    "Shift+Tab wraps the other way",
  );
});
