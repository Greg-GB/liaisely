// md.ts — the description's markdown subset (LIA-865): the detail
// overlay's description renders through a small escape-first renderer
// instead of a raw pre wall. The timeline.ts/due.ts precedent: pure
// helpers — no DOM, no clock, no network — unit-tested on the emitted
// dist (web/tests/md.test.ts), like the other module pins. The
// artifact render route (the server-side internal/markdown subset)
// stays as-is; this module covers the description only.
//
// Law: escape-first. Every text run is HTML-escaped BEFORE any inline
// markup is applied, and the output is assembled from escaped runs and
// a fixed tag set — raw input never reaches the output unescaped. A
// description carrying a script tag renders as text (pinned in
// md.test.ts). Links are http(s)-only; any other scheme renders as
// its literal text.
//
// ponytail: flat lists (no nesting), a fixed inline subset (bold,
// italic, code, links), no quote blocks or tables — the description's
// actual usage. Add a feature when a description needs it.
const ESC = {
    "&": "&amp;",
    "<": "&lt;",
    ">": "&gt;",
    '"': "&quot;",
    "'": "&#39;",
};
function esc(s) {
    return s.replace(/[&<>"']/g, (c) => ESC[c]);
}
// The inline subset, applied over ESCAPED text. Code spans come first
// in the alternation: their content is inert (a ** inside `code` stays
// literal). The link arm matches only http(s) URLs — anything else
// never becomes an anchor.
const INLINE = /(`[^`]*`)|(\*\*[^*]+\*\*)|(\*[^*]+\*)|(\[([^\]]*)\]\(\s*(https?:\/\/[^)\s]+)\s*\))/g;
function inline(s) {
    return s.replace(INLINE, (_m, code, bold, ital, _link, text, url) => {
        if (code !== undefined)
            return "<code>" + code.slice(1, -1) + "</code>";
        if (bold !== undefined)
            return "<strong>" + bold.slice(2, -2) + "</strong>";
        if (ital !== undefined)
            return "<em>" + ital.slice(1, -1) + "</em>";
        // text and url are already escaped; the escaped url is safe inside
        // the double-quoted attribute (a quote became &quot;).
        return '<a href="' + url + '" target="_blank" rel="noopener">' + text + "</a>";
    });
}
const FENCE = /^\s*(```|~~~)/;
const HEADING = /^(#{1,6})\s+(.*)$/;
const LIST_ITEM = /^(\s*)([-*]|\d+\.)\s+(.*)$/;
// renderMarkdown — the description source as HTML built from escaped
// runs and a fixed tag set (the escape-first law above). Blocks:
// headings (# .. ###### map to h3..h6 — the overlay's section heads
// are h3, so the description's heads sit below them), flat bullet and
// ordered lists, fenced code, paragraphs (single newlines become
// <br> — a task description's line breaks are the author's formatting).
export function renderMarkdown(src) {
    if (!src)
        return "";
    const out = [];
    let para = [];
    let list = [];
    let listTag = "";
    let fence = null;
    const flushPara = () => {
        if (para.length) {
            out.push("<p>" + para.map((l) => inline(esc(l))).join("<br>") + "</p>");
            para = [];
        }
    };
    const flushList = () => {
        if (list.length) {
            out.push("<" +
                listTag +
                ">" +
                list.map((li) => "<li>" + inline(esc(li)) + "</li>").join("") +
                "</" +
                listTag +
                ">");
            list = [];
            listTag = "";
        }
    };
    const flushFence = () => {
        if (fence) {
            out.push("<pre><code>" + esc(fence.join("\n")) + "</code></pre>");
            fence = null;
        }
    };
    for (const line of src.replace(/\r\n?/g, "\n").split("\n")) {
        if (fence) {
            if (FENCE.test(line))
                flushFence();
            else
                fence.push(line);
            continue;
        }
        if (FENCE.test(line)) {
            flushPara();
            flushList();
            fence = [];
            continue;
        }
        if (!line.trim()) {
            flushPara();
            flushList();
            continue;
        }
        const h = HEADING.exec(line);
        if (h) {
            flushPara();
            flushList();
            const lvl = Math.min(6, h[1].length + 2);
            out.push("<h" + lvl + ">" + inline(esc(h[2])) + "</h" + lvl + ">");
            continue;
        }
        const li = LIST_ITEM.exec(line);
        if (li) {
            flushPara();
            const tag = /^\d+\./.test(li[2]) ? "ol" : "ul";
            if (list.length && tag !== listTag)
                flushList();
            if (!list.length)
                listTag = tag;
            list.push(li[3]);
            continue;
        }
        flushList();
        para.push(line);
    }
    flushPara();
    flushList();
    flushFence(); // an unterminated fence still renders its content
    return out.join("");
}
