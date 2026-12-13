/**
 * The search-scope pin (LIA-646): while a search is active, the stats
 * box's windowed done counts run over the search MATCHES (state.tasks
 * is the result set), while every other number in the box is
 * board-wide (the server's stats call). The box must say so where the
 * numbers are read — a silent mixed scope is a misread. Pin on the
 * EMITTED dist/main.js, like the other page-contract pins.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const main = readFileSync(new URL("../dist/main.js", import.meta.url), "utf8");

test("the stats box labels its search scope (LIA-646)", () => {
  assert.ok(
    main.includes("scope: the done counts below are the matches"),
    "while a search is active, the stats box must state that the done counts are the search's matches",
  );
  assert.ok(
    main.includes("the other numbers in this box are board-wide"),
    "the label must also name what stays board-wide (the server's stats call)",
  );
  assert.ok(
    /if \(state\.search\)\s*\n\s*box\.appendChild/.test(main),
    "the scope label must be conditional on the active search",
  );
});
