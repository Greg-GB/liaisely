/**
 * The description-renderer pin (LIA-865): the detail overlay's
 * description renders through the md subset instead of a raw pre wall.
 * Pure, pinned on the EMITTED dist/ (npm run build first), like the
 * other module pins:
 *
 * - headings map to h3..h6 (the overlay's section heads are h3);
 * - flat bullet and ordered lists (a marker switch splits the runs);
 * - the inline subset: bold, italic, code spans (inert content),
 *   http(s)-only links with rel="noopener";
 * - fenced code blocks (an unterminated fence still renders);
 * - paragraphs keep the author's line breaks;
 * - ESCAPING, the law's other half: a script tag or an angle bracket
 *   renders as text, never markup; a non-http link stays literal.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { renderMarkdown } from "../dist/md.js";

test("headings map to h3..h6", () => {
  assert.equal(renderMarkdown("# a"), "<h3>a</h3>");
  assert.equal(renderMarkdown("### b"), "<h5>b</h5>");
  assert.equal(renderMarkdown("###### c"), "<h6>c</h6>");
});

test("flat lists: bullets and ordered, a marker switch splits", () => {
  assert.equal(renderMarkdown("- a\n- b"), "<ul><li>a</li><li>b</li></ul>");
  assert.equal(renderMarkdown("1. a\n2. b"), "<ol><li>a</li><li>b</li></ol>");
  assert.equal(renderMarkdown("- a\n1. b"), "<ul><li>a</li></ul><ol><li>b</li></ol>");
});

test("the inline subset: bold, italic, inert code spans", () => {
  assert.equal(renderMarkdown("**b** and *i*"), "<p><strong>b</strong> and <em>i</em></p>");
  assert.equal(renderMarkdown("`**x**`"), "<p><code>**x**</code></p>");
});

test("links are http(s)-only with rel noopener", () => {
  assert.equal(
    renderMarkdown("[t](https://x.dev/a)"),
    '<p><a href="https://x.dev/a" target="_blank" rel="noopener">t</a></p>',
  );
  // any other scheme stays literal text — never an anchor
  const js = renderMarkdown("[t](javascript:alert(1))");
  assert.ok(!js.includes("<a "), "a non-http link must not become an anchor");
  assert.ok(js.includes("javascript:alert(1)"));
});

test("escaping: markup in the source renders as text", () => {
  const out = renderMarkdown("<script>alert(1)</script> & \"q\"");
  assert.ok(!out.includes("<script"), "a raw script tag must never ship");
  assert.ok(out.includes("&lt;script&gt;"));
  assert.ok(out.includes("&amp;"));
  assert.ok(out.includes("&quot;"));
});

test("fenced code: inert content, unterminated fence still renders", () => {
  assert.equal(renderMarkdown("```\ncode **here**\n```"), "<pre><code>code **here**</code></pre>");
  assert.equal(renderMarkdown("```\nx"), "<pre><code>x</code></pre>");
});

test("paragraphs keep the author's line breaks", () => {
  assert.equal(renderMarkdown("a\nb\n\nc"), "<p>a<br>b</p><p>c</p>");
});

test("empty source renders empty", () => {
  assert.equal(renderMarkdown(""), "");
});

test("the detail overlay wires the renderer (emitted dist)", () => {
  const detail = readFileSync(new URL("../dist/detail.js", import.meta.url), "utf8");
  assert.ok(detail.includes("./md.js"), "detail.js must import the md module");
  assert.ok(detail.includes("renderMarkdown("), "the description must render through renderMarkdown");
});