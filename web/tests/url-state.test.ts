/**
 * The URL-state pin (LIA-644): the board page's shareable context —
 * board + view — round-trips through the URL. The pins, on the EMITTED
 * dist/ (npm run build first), like the other main.js pins
 * (token-hint.test.ts, url-token.test.ts):
 *
 * - boot reads BOTH `board` and `view` from the query;
 * - board and view changes write `?board=…&view=…` with
 *   history.replaceState (page state, not history — the back button
 *   never walks view changes);
 * - the URL carries no credential: the query builder sets only board
 *   and view (the ?token= path is dead, LIA-319 — url-token.test.ts
 *   pins the reader side, this pins the writer side);
 * - the board window's scope is visible: a "done:" label in front of
 *   the timeframe buttons, which lens the done archive (the end-role
 *   columns) and the per-agent done counts (the LIA-635 law, lensed
 *   LIA-649 — the present-tense columns stay point-in-time).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const main = readFileSync(new URL("../dist/main.js", import.meta.url), "utf8");

test("boot reads board and view from the URL (LIA-644)", () => {
  assert.ok(
    main.includes('.get("board")'),
    "boot must read the board from the query",
  );
  assert.ok(
    main.includes('.get("view")'),
    "boot must read the view from the query",
  );
});

test("board and view changes are replaceState, never pushState (LIA-644)", () => {
  assert.ok(
    main.includes("history.replaceState"),
    "the URL sync must be replaceState — view changes are page state, not history",
  );
  assert.ok(
    !main.includes("history.pushState"),
    "no pushState: the back button must not walk view changes",
  );
});

test("the URL query carries board and view only — no credential (LIA-644, LIA-319)", () => {
  assert.ok(
    main.includes('p.set("board", board)'),
    "the query builder must set the board",
  );
  assert.ok(
    main.includes('p.set("view", view)'),
    "the query builder must set the view (a non-default one)",
  );
  assert.ok(
    !main.includes('.set("token"'),
    "the query builder must never set a credential in the URL",
  );
});

test("the board window labels its scope: 'done:' (LIA-649, LIA-635)", () => {
  assert.ok(
    main.includes('el("span", "done:", "dim")'),
    "the timeframe buttons must carry the visible scope label (the .dim idiom)",
  );
});
