/**
 * The card tooltip contract (LIA-953): every truncating text node on
 * a card carries its full reading in the title attribute — the ellipsis
 * never eats information. Pinned on the EMITTED dist/ (the exact bytes
 * the binary serve), like the other dist pins:
 *
 * - the title line carries the full title (LIA-565, predates this pin);
 * - the review-decision line's tooltip LEADS with the full line — the
 *   reason is what the ellipsis eats — and keeps the rule + setter
 *   behind it (LIA-953: the tooltip used to carry only the rule, so a
 *   truncated reason was lost);
 * - the review-FAIL line always carries its full text, plus the review
 *   note when the store has one (LIA-953: it used to carry the note
 *   only when present, so the bare line truncated with nothing behind).
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const main = readFileSync(new URL("../dist/main.js", import.meta.url), "utf8");

test("the card title line carries its full title (LIA-565)", () => {
  assert.ok(
    main.includes("tt.title = t.title"),
    "main.js: the card's title line must carry t.title in its tooltip",
  );
});

test("the decision line's tooltip leads with the full line (LIA-953)", () => {
  assert.ok(
    main.includes('d.title = dl.tip ? dl.line + "\\n" + dl.tip : dl.line'),
    "main.js: the decision line's tooltip must lead with the full line and keep the rule + setter behind it",
  );
});

test("the review-FAIL line always carries its full text (LIA-953)", () => {
  assert.ok(
    main.includes('d.title = f.review_note ? txt + "\\n" + f.review_note : txt'),
    "main.js: the review-FAIL line's tooltip must carry the line itself, plus the note when present",
  );
});