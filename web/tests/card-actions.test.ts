/**
 * Card quick-actions contract (LIA-801): the done quick action deep-links
 * into the detail overlay's move note — the two faces must agree on the
 * element id. A rename on one side breaks this pin (the dist is the
 * shipped surface, the same target as the route allowlist's scan).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

test("the done quick action and the move note share the move-note id", () => {
  const detail = readFileSync(new URL("../dist/detail.js", import.meta.url), "utf8");
  const main = readFileSync(new URL("../dist/main.js", import.meta.url), "utf8");
  assert.ok(
    detail.includes('"move-note"'),
    "detail.js must stamp the move-note id on the move note input",
  );
  assert.ok(
    main.includes('"move-note"'),
    "main.js must focus the move-note element from the done quick action",
  );
});
