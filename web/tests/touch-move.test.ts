/**
 * The touch move surface (LIA-950): every workflow-legal move is
 * reachable without drag-and-drop, which is dead on touch. The pins
 * sit on the EMITTED dist/ (the exact bytes the binary serves), like
 * the other dist pins:
 *
 * - the card is the non-drag entry: its click handler opens the detail
 *   overlay (the mobile column view shows the SAME card elements — the
 *   .on toggle hides the other columns, it does not re-render them),
 * - the detail overlay builds its move control from moveTargets — the
 *   one offer list dropTargets derives from, so every drop target is
 *   also a menu offer (the move-verb law: one moveTask, engine
 *   referees, never claim on drop),
 * - the ready row carries the quick claim button and the active row
 *   the done quick action (the card-actions pin covers the done side).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const read = (p: string) =>
  readFileSync(new URL(`../dist/${p}`, import.meta.url), "utf8");

const main = read("main.js");
const detail = read("detail.js");

test("the card click opens the detail overlay (the non-drag move entry)", () => {
  assert.ok(
    main.includes("onclick = () => openDetail(t.key)"),
    "main.js: every card must open the detail overlay on click — the tap path to the move control",
  );
});

test("the detail overlay's move control is built from moveTargets", () => {
  assert.ok(
    detail.includes("moveTargets"),
    "detail.js must build the move control's options from moveTargets",
  );
  assert.ok(
    detail.includes('"move to…")'),
    "detail.js must render the move select with its placeholder",
  );
});

test("the move select's writes go through moveTask or claimTask (never claim on drop)", () => {
  assert.ok(
    detail.includes("moveTask("),
    "detail.js must move through the client's moveTask",
  );
  assert.ok(
    detail.includes("claimTask("),
    "detail.js must claim through the client's claimTask (the claim verb is its own call)",
  );
});

test("the ready row carries the quick claim button", () => {
  assert.ok(
    main.includes("quickClaim"),
    "main.js must offer the ready row's quick claim (a touch-reachable claim)",
  );
});

test("dropTargets is derived from moveTargets — the menu and the drop share one law", () => {
  // The pure law lives in moves.ts and its suite; this pin holds the
  // emitted copies to it: the drop gate's legality list comes from the
  // same offers the menu renders.
  const moves = read("moves.js");
  assert.ok(
    /function dropTargets[\s\S]{0,400}moveTargets/.test(moves),
    "moves.js: dropTargets must iterate moveTargets (one offer list, two faces)",
  );
});