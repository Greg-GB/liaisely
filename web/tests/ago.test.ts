/**
 * The ago() pin (LIA-402): the page's relative-time helper must render
 * a FUTURE instant as a future ("in 5m"), not as the past. The old
 * zero-clamp (Math.max(0, now - t)) rendered "0s ago" for an instant
 * that had not arrived yet — a claim expiry in the future read as the
 * past, which is how the owner noticed (2026-11-20 UI pass).
 *
 * Like the other main.js pins, this runs against the EMITTED dist/
 * (npm run build first): the pin is on the shipped bytes, not a source
 * copy. It reads the dist union (every dist .js, like the Go
 * page-contract pins) so a module split (LIA-422) cannot move the
 * helper out of the file the pin watched.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import { join } from "node:path";

const distDir = new URL("../dist/", import.meta.url);
const main = readdirSync(distDir)
  .filter((f) => f.endsWith(".js"))
  .map((f) => readFileSync(join(distDir.pathname, f), "utf8"))
  .join("\n");

test("ago() renders a future instant as a future, not the past (LIA-402)", () => {
  assert.ok(
    main.includes('s >= 0 ? "ago" : "in"'),
    "ago() must pick the ago/in suffix from the sign of now - t — the future branch is the fix",
  );
  assert.ok(
    main.includes("Math.abs(s)"),
    "ago() must take the magnitude of the offset — a future offset is still a span",
  );
  assert.ok(
    !main.includes("Math.max(0, (Date.now() - t) / 1000)"),
    "the zero-clamp that rendered future instants as '0s ago' must be gone",
  );
});
