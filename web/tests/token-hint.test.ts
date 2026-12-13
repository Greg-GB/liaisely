/**
 * The token-hint pin (M13, LIA-271) + the session flow (LIA-401): the
 * board page's sign-in form must state the shared-vs-personal
 * distinction — the strict-tokens dead-end. This page is 100% data
 * routes, and on a --strict-tokens server (ON by default since LIA-161)
 * the shared board token authenticates the admin surface only, so a
 * shared token in the field can never open the board: the owner hit
 * exactly this (2026-11-14). The hint carries the note on both
 * surfaces — the default (no token) hint and the rejected-token hint —
 * naming the personal token, its one-token-all-boards property, and
 * the minting verb.
 *
 * LIA-401 pins the one-time-token-entry flow on the shipped bytes:
 * sign-in exchanges the token ONCE (createSession), stores the SESSION
 * — never the raw token — (writeSession), boot prefers the stored
 * session (readSession), and sign-out revokes it server-side
 * (revokeSession). A dead stored session gets its own hint.
 *
 * Like api.test.ts, this runs against the EMITTED dist/ (npm run build
 * first): the pin is on the shipped bytes, not a source copy.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const main = readFileSync(new URL("../dist/main.js", import.meta.url), "utf8");

test("the default sign-in hint asks for a token and names the restriction", () => {
  assert.ok(
    main.includes("sign in with a token below"),
    "the default hint must ask for the sign-in",
  );
  assert.ok(
    main.includes("--strict-tokens server (the default)"),
    "the default hint must name the strict-tokens restriction",
  );
  assert.ok(
    main.includes("opens every board on this server"),
    "the default hint must state one token covers all boards",
  );
  assert.ok(
    main.includes("liaisely token add"),
    "the default hint must name the minting verb",
  );
});

test("the rejected-token hint carries the shared-token dead-end note", () => {
  assert.ok(
    main.includes(
      "If that was the shared board token, it cannot open this page",
    ),
    "the rejection hint must name the shared-token dead-end",
  );
  assert.ok(
    main.includes("authenticates the admin surface only"),
    "the rejection hint must say why: admin surface only",
  );
});

test("the token hint is one line, with the full note in its title attribute (M13, LIA-388)", () => {
  assert.ok(
    main.includes("h.title = fullNote"),
    "showTokenForm must ride the full note in the title attribute, not the panel",
  );
  assert.ok(
    main.includes('inp.type = nowText ? "text" : "password"'),
    "the show/hide toggle must flip the input's type and back",
  );
  assert.ok(
    main.includes("token-switch"),
    "the client must wire the header switch-token button",
  );
  assert.ok(
    main.includes(
      "the current session stays active until the new token signs in",
    ),
    "the switch hint must state that the current session stays active",
  );
});

test("the sign-in flow is one-time-token-entry (LIA-401)", () => {
  assert.ok(
    main.includes("createSession()"),
    "sign-in must exchange the token for a session (createSession)",
  );
  assert.ok(
    main.includes("writeSession(TOKEN)"),
    "the page must store the SESSION after the exchange — never the raw token",
  );
  assert.ok(
    main.includes("readSession()"),
    "boot must prefer the stored session (readSession)",
  );
  assert.ok(
    main.includes("revokeSession(dead)"),
    "sign-out must revoke the session server-side (revokeSession)",
  );
  assert.ok(
    main.includes(
      "the saved session no longer works (expired or revoked)",
    ),
    "a dead stored session must get its own sign-in hint",
  );
  assert.ok(
    !main.includes("encryptToken"),
    "the passphrase-encrypted remember is retired (no crypto in the shipped page)",
  );
});
