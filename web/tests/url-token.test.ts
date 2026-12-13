/**
 * The ?token= retirement pin (M13, LIA-319): the board page never reads
 * a credential from the URL. A token in the URL leaks into access
 * logs, proxies, and Referer headers, so the in-page field (and the
 * remember surface) is the only credential path — and the emitted
 * page must show it: no `.get("token")` parse, and no hint text that
 * offers the viewer the URL form. (Source comments documenting the
 * retirement name the parameter; the pins target the viewer-facing
 * surface.)
 *
 * Like token-hint.test.ts, this runs against the EMITTED dist/ (npm
 * run build first): the pin is on the shipped bytes, not a source
 * copy.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const main = readFileSync(new URL("../dist/main.js", import.meta.url), "utf8");

test("the emitted page does not parse the token from the URL (M13, LIA-319)", () => {
  assert.ok(
    !main.includes('.get("token")'),
    "dist must not read the token from the URL — the field is the only credential path",
  );
});

test("no hint offers the viewer the URL form (M13, LIA-319)", () => {
  assert.ok(
    !main.includes("/board?token="),
    "no hint text may steer a viewer back to the URL form",
  );
});
