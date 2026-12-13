/**
 * No-Native-Dialogs Pin (LIA-572)
 * ====================================
 *
 * The page speaks with page-styled controls only: an inline note row
 * for the drag-drop move, two-step arm buttons for the revokes,
 * type-the-name rows for the deletes. The built client therefore must
 * not reference window.prompt, window.alert, or window.confirm
 * anywhere — a regression to a native dialog reappears here as a
 * failing test before it reaches a browser.
 *
 * The pin reads the EMITTED dist/ union (the exact bytes the browser
 * runs), like the board page-contract pins.
 */
import { readFileSync, readdirSync } from "node:fs";
import { join } from "node:path";
import assert from "node:assert/strict";
import test from "node:test";

const distDir = new URL("../dist/", import.meta.url);
const sources = readdirSync(distDir)
  .filter((f) => f.endsWith(".js"))
  .map((f) => readFileSync(join(distDir.pathname, f), "utf8"));

test("the built client carries no native dialogs (LIA-572)", () => {
  assert.ok(sources.length > 0, "dist/ has no .js to pin");
  for (const src of sources) {
    for (const bad of ["window.prompt", "window.alert", "window.confirm"]) {
      assert.ok(!src.includes(bad), "dist/ still references " + bad);
    }
  }
});
