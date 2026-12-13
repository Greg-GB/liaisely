// admin-cards.test.ts — the admin surface's card layout (LIA-926): the
// wall of text became section cards (title + purpose caption), key/value
// fact rows with status chips for booleans, small tables for the
// roster/tokens/accounts, and a separated danger card for the
// destructive verb — plus a jump row that scrolls to each section.
// Presentation only: every engine call, value, flash, and verbatim
// refusal is unchanged (pinned in admin.test.ts + the Go admin-ops
// markers). These pins run against the EMITTED dist/ (npm run build
// first) and the shell (internal/api/board.html), like the other
// view pins.
import { test } from "node:test";
import assert from "node:assert";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { fileURLToPath } from "node:url";

const here = fileURLToPath(new URL(".", import.meta.url));
const admin = readFileSync(join(here, "..", "dist", "admin.js"), "utf8");
const boardHtml = readFileSync(
  join(here, "..", "..", "internal", "api", "board.html"),
  "utf8",
);

test("the admin surface is section cards, not a flat .sub stream (LIA-926)", () => {
  // The card builder: every section renders inside .admin-card, the
  // destructive card takes the danger accent, and the danger card
  // exists only for the board-operations section.
  assert.match(admin, /"admin-card"/, "the section card class must be emitted");
  assert.match(admin, /"admin-card danger"/, "the danger card class must be emitted");
  assert.match(admin, /admin-sec-danger/, "the danger section id must be emitted");
  // The flat .sub header stream is gone from the admin section.
  assert.equal(
    admin.indexOf('"sub"'),
    -1,
    "the admin section must not emit bare .sub headers anymore (LIA-926)",
  );
  // The old flat header string is replaced by the card title.
  assert.equal(
    admin.indexOf("Workflow (editable JSON)"),
    -1,
    "the old workflow header rides the card caption now (LIA-926)",
  );
});

test("deployment/running facts are key/value rows with status chips (LIA-926)", () => {
  // The kv builder + the chip tones.
  assert.match(admin, /"kv"/, "the key/value row class must be emitted");
  assert.match(admin, /"chip stat " \+ tone/, "the status chip builder must be emitted");
  for (const tone of ["on", "off", "warn", "bad"]) {
    assert.ok(admin.includes('"' + tone + '"'), `the ${tone} chip tone must be reachable`);
  }
  // The shell carries the styles: card, danger accent, kv grid, chip
  // tones, and the read-only caption vocabulary.
  for (const css of [
    "#admin .admin-card {",
    "#admin .admin-card.danger {",
    "#admin .admin-title {",
    "#admin .admin-cap {",
    "#admin .kv {",
    "#admin .chip.stat.on {",
    "#admin .chip.stat.off {",
    "#admin .chip.stat.warn {",
    "#admin .chip.stat.bad {",
  ]) {
    assert.ok(boardHtml.includes(css), `board.html must carry the CSS rule ${css}`);
  }
});

test("the jump row scrolls to each section (LIA-926)", () => {
  assert.match(admin, /"admin-jump"/, "the jump row must be emitted");
  assert.match(admin, /scrollIntoView\(/, "a jump chip must scroll its section into view");
  // Every section id has a jump chip: the card ids and the jump labels
  // ride the same card() call.
  for (const id of [
    "admin-sec-deployment",
    "admin-sec-running",
    "admin-sec-roster",
    "admin-sec-workflow",
    "admin-sec-board",
    "admin-sec-bounds",
    "admin-sec-tokens",
    "admin-sec-accounts",
    "admin-sec-danger",
  ]) {
    assert.ok(admin.includes(id), `the section id ${id} must be emitted`);
  }
  assert.ok(boardHtml.includes("#admin .admin-jump {"), "board.html must style the jump row");
});

test("the roster/tokens/accounts read as tables, actions right-aligned (LIA-926)", () => {
  assert.match(admin, /"arow "/, "the table row class must be emitted");
  assert.match(admin, /agrid4/, "the four-column grid must be emitted");
  assert.match(admin, /agrid5/, "the five-column grid must be emitted");
  assert.match(admin, /"acts"/, "the right-aligned actions cell must be emitted");
  assert.match(admin, /"confwrap"/, "the account-delete confirm must span the grid");
  for (const css of [
    "#admin .arow {",
    "#admin .agrid4 {",
    "#admin .agrid5 {",
    "#admin .arow-head {",
    "#admin .acts {",
    "#admin .confwrap {",
    "#admin .btn.danger {",
  ]) {
    assert.ok(boardHtml.includes(css), `board.html must carry the CSS rule ${css}`);
  }
});

test("the mobile face collapses the grids — no horizontal overflow (LIA-926)", () => {
  // The 640px block: kv to one column, tables to one column, header
  // rows hidden, actions left-aligned.
  const block = boardHtml.slice(boardHtml.indexOf("@media (max-width: 640px)"));
  assert.ok(block.includes("#admin .kv { grid-template-columns: 1fr;"), "kv must collapse on mobile");
  assert.ok(block.includes("#admin .agrid4, #admin .agrid5 { grid-template-columns: 1fr;"), "tables must collapse on mobile");
  assert.ok(block.includes("#admin .arow-head { display: none; }"), "the header row is desktop-only");
});