/**
 * The command palette pin (LIA-956): the typeahead rule is pure
 * (palette.ts — no DOM, no network, unit-tested like search-scope), and
 * the wiring lives in the emitted page: Cmd/Ctrl+K opens the palette over
 * the EXISTING handlers (openView for every view, openNewTask, the search
 * field, the active-only toggle's own change listener) — no second action
 * registry, no native dialog. Pin on the emitted dist, like the other
 * page-contract pins.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { paletteFilter } from "../dist/palette.js";

test("paletteFilter: an empty or blank query returns the list unchanged", () => {
  const acts: { label: string; keys?: string }[] = [
    { label: "board" },
    { label: "events", keys: "f" },
    { label: "new task", keys: "n" },
  ];
  assert.deepEqual(paletteFilter(acts, ""), acts);
  assert.deepEqual(paletteFilter(acts, "   "), acts);
});

test("paletteFilter: case-insensitive substring on the label", () => {
  const acts: { label: string; keys?: string }[] = [
    { label: "board" },
    { label: "focus search" },
    { label: "new task" },
  ];
  assert.deepEqual(
    paletteFilter(acts, "SEA").map((a: { label: string }) => a.label),
    ["focus search"],
  );
  assert.deepEqual(
    paletteFilter(acts, "BOARD").map((a: { label: string }) => a.label),
    ["board"],
  );
  assert.deepEqual(paletteFilter(acts, "zzz"), []);
});

test("paletteFilter: the row's shortcut key matches too", () => {
  const acts: { label: string; keys?: string }[] = [
    { label: "events", keys: "f" }, // "f" is not in the label — a key-only match
    { label: "board" }, // no keys at all
  ];
  assert.deepEqual(
    paletteFilter(acts, "f").map((a: { label: string }) => a.label),
    ["events"],
  );
  assert.deepEqual(
    paletteFilter(acts, "b").map((a: { label: string }) => a.label),
    ["board"],
  );
  // a row without keys never matches on keys alone
  assert.deepEqual(paletteFilter(acts, "x"), []);
  const withSlash: { label: string; keys?: string }[] = [
    { label: "focus search", keys: "/" },
  ];
  assert.deepEqual(
    paletteFilter(withSlash, "/").map((a: { label: string }) => a.label),
    ["focus search"],
  );
});

test("paletteFilter: purity — the input list is not mutated", () => {
  const acts: { label: string; keys?: string }[] = [{ label: "board" }, { label: "events", keys: "f" }];
  const snapshot = JSON.parse(JSON.stringify(acts));
  paletteFilter(acts, "board");
  paletteFilter(acts, "f");
  assert.deepEqual(acts, snapshot);
});

test("the emitted page wires the palette over the existing handlers (LIA-956)", () => {
  const main = readFileSync(new URL("../dist/main.js", import.meta.url), "utf8");
  // Cmd/Ctrl+K opens the palette — checked before the typing guard.
  assert.ok(
    main.includes('if ((e.metaKey || e.ctrlKey) && (e.key === "k" || e.key === "K")) {'),
    "dist/main.js missing the Cmd/Ctrl+K palette shortcut",
  );
  assert.ok(main.includes("openPalette()"), "dist/main.js missing the openPalette call");
  // No second action registry: the rows call the page-scope handlers.
  assert.ok(main.includes('openView("board")'), "dist/main.js missing the board view action");
  assert.ok(main.includes("openNewTask()"), "dist/main.js missing the new-task action");
  assert.ok(
    main.includes('dispatchEvent(new Event("change"))'),
    "dist/main.js missing the active-only toggle reuse",
  );
  // The typeahead goes through the pure helper.
  assert.ok(
    main.includes("paletteFilter(acts, input.value)"),
    "dist/main.js missing the paletteFilter wiring",
  );
  // The rows and the filter field carry the palette classes.
  assert.ok(main.includes('"pal-filter"'), "dist/main.js missing the filter field");
  assert.ok(main.includes('"pal-row"'), "dist/main.js missing the action rows");
  assert.ok(main.includes('"pal-key"'), "dist/main.js missing the key badges");
});