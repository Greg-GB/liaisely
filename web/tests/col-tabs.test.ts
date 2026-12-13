/**
 * The mobile column tab bar pin (LIA-889): on a phone (<=640px) the
 * board reads one column at a time — the status tab bar (the dot, the
 * label, the count per column) is the column navigation, the active
 * column takes the full width, and the rest leave the strip. The
 * desktop strip is the law untouched.
 *
 * The pins, on the EMITTED dist/ (npm run build first) and the shell
 * (internal/api/board.html), like the other main.js pins:
 *
 * - the column carries its status key (the tab bar's join key), and
 *   the bar gets one tab per visible column — the column header's own
 *   vocabulary (the status dot, the label, the count pill);
 * - a tab click marks the active column; the .on mark rides both faces
 *   (the tab and its column) — the page's single active-state
 *   treatment;
 * - a re-render keeps the active column while it stays visible; a
 *   vanished one (a board switch, the active-only toggle) falls back
 *   to the first;
 * - the bar is a mobile face: the base rule hides it, the media block
 *   shows it, hides the non-active columns, and gives the active one
 *   the full width.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const read = (p: string) =>
  readFileSync(new URL(`../dist/${p}`, import.meta.url), "utf8");

const main = read("main.js");
const shell = readFileSync(
  new URL("../../internal/api/board.html", import.meta.url),
  "utf8",
);

test("the column carries its status key, the tab bar's join key (LIA-889)", () => {
  assert.ok(
    main.includes("col.dataset.status = st.key"),
    "each column must carry its status key — the tab bar joins on it",
  );
});

test("the tab bar carries the column header's vocabulary (LIA-889)", () => {
  assert.ok(
    main.includes('"col-tab"'),
    "the tabs must wear the .col-tab class",
  );
  assert.ok(
    main.includes('el("span", null, "cdot st-" + v.st.key)'),
    "each tab must carry the column's status dot",
  );
  assert.ok(
    main.includes('el("span", v.st.label)'),
    "each tab must carry the column's label",
  );
  assert.ok(
    main.includes('el("span", String(v.list.length), "count")'),
    "each tab must carry the column's count",
  );
});

test("a tab click switches the active column on both faces (LIA-889)", () => {
  assert.ok(
    main.includes("function setActiveCol(key)"),
    "the tab bar needs its switch",
  );
  assert.ok(
    main.includes("col.classList.toggle(\"on\", col.dataset.status === key)"),
    "the switch must mark the active column",
  );
  assert.ok(
    main.includes("tab.classList.toggle(\"on\", tab.dataset.status === key)"),
    "the switch must mark the active tab",
  );
});

test("a re-render keeps the active column; a vanished one falls back to the first (LIA-889)", () => {
  assert.ok(
    main.includes("if (!visible.some((v) => v.st.key === active))"),
    "the active column survives a re-render while it stays visible",
  );
  assert.ok(
    main.includes("active = visible.length ? visible[0].st.key : null;"),
    "a vanished active column (board switch, active-only) falls back to the first",
  );
});

test("the bar is a mobile face: hidden at the base, shown in the media block (LIA-889)", () => {
  assert.ok(
    shell.includes("#col-tabs { display: none; }"),
    "the base rule hides the bar — the desktop strip is the navigation",
  );
  assert.ok(
    shell.includes("#col-tabs:empty { display: none; }"),
    "an empty bar (no board loaded) hides itself",
  );
  assert.ok(
    shell.includes("#col-tabs { display: flex;"),
    "the media block shows the bar",
  );
});

test("the one-column law: the active column full width, the rest out (LIA-889)", () => {
  assert.ok(
    shell.includes("main#cols .col:not(.on) { display: none; }"),
    "the non-active columns leave the strip on a phone",
  );
  assert.ok(
    shell.includes("main#cols .col.on { flex: 0 0 100%;"),
    "the active column takes the full width on a phone",
  );
});

test("the desktop strip is untouched (LIA-889)", () => {
  assert.ok(
    shell.includes("flex: 1 1 180px; min-width: 180px; max-width: 240px;"),
    "the desktop column sizing stays",
  );
  assert.ok(
    shell.includes("main#cols { flex: 1; min-width: 0; overflow-x: auto;"),
    "the desktop strip stays the horizontal scroller",
  );
});
