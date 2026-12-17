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

test("the auto-merge card carries the board's GitHub repo binding (read + save)", () => {
  // The binding (the per-board repo the URL-less PR artifacts and
  // discovery observe against) is operator-settable from the card: the
  // field reads the board's current binding, the save writes it through
  // the client's setter, and the card's caption states the inheritance
  // (empty clears back to the server's configured repo). Presentation
  // pins against the emitted dist — the engine is the referee (the
  // owner/repo shape, the caller class); the save's route/verb/method
  // is pinned in api.test.ts's coverage table.
  assert.match(admin, /"github repo"/, "the binding's key/value row must be emitted");
  assert.match(admin, /"save repo"/, "the binding's save button must be emitted");
  assert.match(admin, /\.setGitHubRepo\(/, "the save path must ride the client's setter");
  assert.match(admin, /\.github_repo\b/, "the field must read the board's current binding");
  assert.ok(
    admin.includes("owner/repo"),
    "the field must state the owner/repo shape",
  );
});

test("the auto-merge act's state is visible on the Deployment card", () => {
  // The perimeter law's one fact — is the merge act enabled? — rides a
  // status chip on the Deployment card, above the bounds. The wire
  // already carried `on` (model.InfoAutoMerge.On); the card simply never
  // rendered it. The absent branch (the poller's opt-in off) keeps its
  // own "off" row.
  assert.match(admin, /"auto-merge act"/, "the act's key/value row must be emitted");
  assert.match(
    admin,
    /i\.auto_merge\.on \? "on" : "off"/,
    "the chip must read the act's on state",
  );
});

test("the auto-merge card predicts whether this board merges", () => {
  // The board-level prediction: a yes/no chip + a dim reason naming the
  // governing gate. The inputs are the ones the UI can see — the server
  // act, the kill switch, the board posture, the proof mode, the repo
  // binding; the row-level gates stay with the row's refusal mark, so
  // the prediction says so instead of claiming to see them.
  assert.match(admin, /"will merge\?"/, "the prediction's key/value row must be emitted");
  // Every governing board-level gate names itself in the reason.
  for (const reason of [
    "the poller's opt-in is off",
    "frozen (the kill switch)",
    "the server act is off",
    "the board posture is off",
  ]) {
    assert.ok(admin.includes(reason), `the ${reason} reason must be emitted`);
  }
  // The yes case names the ingredients and defers the row gates.
  assert.ok(admin.includes("act on · posture"), "the yes reason must name the act + posture");
  assert.ok(
    admin.includes("the row gates (no-auto, bounds, verdict, bar check) decide per PR"),
    "the yes reason must defer the row-level gates",
  );
  // The server's configured repo is not on the wire: an empty binding is
  // named without asserting its value.
  assert.ok(
    admin.includes("the server's configured repo"),
    "an empty binding must name the inheritance without asserting the server's value",
  );
});