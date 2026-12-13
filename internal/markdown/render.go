// SPDX-License-Identifier: AGPL-3.0-only

// Package markdown — the hand-rolled markdown renderer for the artifact
// render route (M13, LIA-312). No dependency (the no-new-deps law): a
// small, documented subset, escape-first, so the output is safe by
// construction — every text line is HTML-escaped BEFORE any tag is
// re-introduced, and the only tags in the output are the ones this file
// writes.
//
// The subset (everything else passes through as escaped text):
//
//   - fenced code blocks (``` with an optional language tag)
//   - ATX headings (# through ######)
//   - thematic breaks (a line of three or more -, * or =)
//   - blockquotes (a line starting with "> ")
//   - unordered lists (-, * or + item) and ordered lists (1. item)
//   - paragraphs (consecutive non-blank lines, joined with <br>)
//   - inline: code spans (`x`), **bold**, *italic*, [text](url) — the
//     link target must be http(s); anything else renders as plain text
package markdown

import (
	"fmt"
	"html"
	"strings"
)

// Render converts src (the supported markdown subset) to an HTML
// fragment. The output is safe to inject: every input byte that is
// emitted as text is HTML-escaped first, and the only elements emitted
// are h1-h6, p, pre, code, ul, ol, li, blockquote, hr, br and a (with
// an http(s) href).
func Render(src string) string {
	var b strings.Builder
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	// A trailing newline splits to a final empty line: drop it (the
	// split artifact), or an unclosed fence keeps a stray blank row.
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	i := 0
	for i < len(lines) {
		line := lines[i]

		// Fenced code block: the contents are emitted verbatim,
		// line by line escaped — no inline markup inside a fence.
		if strings.HasPrefix(line, "```") {
			var code []string
			i++
			for i < len(lines) && !strings.HasPrefix(lines[i], "```") {
				code = append(code, html.EscapeString(lines[i]))
				i++
			}
			i++ // the closing fence (or one past the end)
			fmt.Fprintf(&b, "<pre><code>%s</code></pre>\n", strings.Join(code, "\n"))
			continue
		}

		// Blank line: the paragraph separator — nothing to emit.
		if strings.TrimSpace(line) == "" {
			i++
			continue
		}

		// ATX heading.
		if n := countHashes(line); n >= 1 && n <= 6 {
			text := strings.TrimPrefix(strings.TrimPrefix(line, strings.Repeat("#", n)), " ")
			fmt.Fprintf(&b, "<h%d>%s</h%d>\n", n, inline(html.EscapeString(text)), n)
			i++
			continue
		}

		// Thematic break: a line of three or more of -, * or =.
		if isThematicBreak(line) {
			b.WriteString("<hr>\n")
			i++
			continue
		}

		// Blockquote (single level: the inner lines are rendered inline).
		if strings.HasPrefix(line, "> ") || line == ">" {
			var quoted []string
			for i < len(lines) && (strings.HasPrefix(lines[i], "> ") || lines[i] == ">") {
				inner := lines[i]
				if inner == ">" {
					quoted = append(quoted, "")
				} else {
					quoted = append(quoted, html.EscapeString(strings.TrimPrefix(inner, "> ")))
				}
				i++
			}
			fmt.Fprintf(&b, "<blockquote>%s</blockquote>\n", inline(strings.Join(quoted, "<br>")))
			continue
		}

		// Unordered list.
		if isUnorderedItem(line) {
			b.WriteString("<ul>\n")
			for i < len(lines) && isUnorderedItem(lines[i]) {
				fmt.Fprintf(&b, "<li>%s</li>\n", inline(html.EscapeString(itemText(lines[i]))))
				i++
			}
			b.WriteString("</ul>\n")
			continue
		}

		// Ordered list.
		if isOrderedItem(line) {
			b.WriteString("<ol>\n")
			for i < len(lines) && isOrderedItem(lines[i]) {
				fmt.Fprintf(&b, "<li>%s</li>\n", inline(html.EscapeString(itemText(lines[i]))))
				i++
			}
			b.WriteString("</ol>\n")
			continue
		}

		// Paragraph: consecutive non-blank, non-special lines, escaped
		// as collected (the <br> joiner is re-introduced AFTER the
		// escape, so it survives as a tag).
		var para []string
		for i < len(lines) {
			l := lines[i]
			if strings.TrimSpace(l) == "" ||
				strings.HasPrefix(l, "```") ||
				countHashes(l) >= 1 && countHashes(l) <= 6 ||
				isThematicBreak(l) ||
				strings.HasPrefix(l, "> ") || l == ">" ||
				isUnorderedItem(l) || isOrderedItem(l) {
				break
			}
			para = append(para, html.EscapeString(l))
			i++
		}
		fmt.Fprintf(&b, "<p>%s</p>\n", inline(strings.Join(para, "<br>")))
	}
	return b.String()
}

// countHashes — the run of leading '#' of a line (0 when it does not
// start with one, is over six, or the hashes are not followed by a
// space — "####### seven" is a paragraph, not a heading).
func countHashes(line string) int {
	n := 0
	for n < len(line) && line[n] == '#' {
		n++
	}
	if n == 0 || n > 6 || n == len(line) || line[n] != ' ' {
		return 0
	}
	return n
}

// isThematicBreak — a line of three or more of one of -, * or = (the
// markdown horizontal rule).
func isThematicBreak(line string) bool {
	t := strings.TrimSpace(line)
	if len(t) < 3 {
		return false
	}
	c := t[0]
	if c != '-' && c != '*' && c != '=' {
		return false
	}
	for _, r := range t {
		if r != rune(c) {
			return false
		}
	}
	return true
}

func isUnorderedItem(line string) bool {
	return (strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") || strings.HasPrefix(line, "+ "))
}

func isOrderedItem(line string) bool {
	for i := 0; i < len(line); i++ {
		if line[i] < '0' || line[i] > '9' {
			return i > 0 && line[i] == '.' && i+1 < len(line) && line[i+1] == ' '
		}
	}
	return false
}

// itemText — the list item's text after the marker.
func itemText(line string) string {
	if isUnorderedItem(line) {
		return line[2:]
	}
	for i := 0; i < len(line); i++ {
		if line[i] == '.' && i+1 < len(line) && line[i+1] == ' ' {
			return line[i+2:]
		}
	}
	return line
}

// inline — the inline transforms over ALREADY-escaped text: code spans
// are carved out first (no markup inside code), then links (an http(s)
// target only), bold, and italic. Every pass preserves the text BEFORE
// the construct it finds (the lost-prefix bug: a pass that consumes
// from the construct on would drop everything left of it).
func inline(s string) string {
	// Code spans: replace `...` with a placeholder the later passes skip.
	type span struct{ text string }
	var spans []span
	var sb strings.Builder
	for {
		open := strings.Index(s, "`")
		if open < 0 {
			sb.WriteString(s)
			break
		}
		closeIdx := strings.Index(s[open+1:], "`")
		if closeIdx < 0 {
			sb.WriteString(s)
			break
		}
		closeIdx += open + 1
		sb.WriteString(s[:open])
		sb.WriteString(fmt.Sprintf("\x00%d\x00", len(spans)))
		spans = append(spans, span{s[open+1 : closeIdx]})
		s = s[closeIdx+1:]
	}
	s = sb.String()

	// Links: [text](url) — the target must be http(s), else the literal
	// text stays. The text itself is inline-processed (bold etc.). The
	// URL was extracted from escaped text, so it is unescaped before the
	// safety check and re-escaped once for the href.
	var lb strings.Builder
	for {
		open := strings.Index(s, "[")
		if open < 0 {
			lb.WriteString(s)
			break
		}
		closeTxt := strings.Index(s[open+1:], "]")
		if closeTxt < 0 {
			lb.WriteString(s)
			break
		}
		closeTxt += open + 1
		rest := s[closeTxt+1:]
		if !strings.HasPrefix(rest, "(") {
			lb.WriteString(s[:open+1])
			s = s[open+1:]
			continue
		}
		endURL := strings.Index(rest, ")")
		if endURL < 0 {
			lb.WriteString(s[:open+1])
			s = s[open+1:]
			continue
		}
		urlRaw := rest[1:endURL]
		text := s[open+1 : closeTxt]
		lb.WriteString(s[:open])
		url := html.UnescapeString(urlRaw)
		if !isSafeURL(url) {
			lb.WriteString("[" + text + "](" + urlRaw + ")")
		} else {
			lb.WriteString("<a href=\"" + html.EscapeString(url) + "\">" + emphasis(text) + "</a>")
		}
		s = rest[endURL+1:]
	}
	s = lb.String()

	s = emphasis(s)

	// Restore the code spans.
	for i, sp := range spans {
		s = strings.Replace(s, fmt.Sprintf("\x00%d\x00", i), "<code>"+sp.text+"</code>", 1)
	}
	return s
}

// emphasis — **bold** then *italic* (bold first: two stars are never
// mistaken for a pair of italics).
func emphasis(s string) string {
	s = replacePairs(s, "**", "<strong>", "</strong>")
	s = replacePairs(s, "*", "<em>", "</em>")
	return s
}

// replacePairs replaces each balanced pair of marker-delimited spans
// with open+inner+close (non-greedy, one pass).
func replacePairs(s, marker, open, close string) string {
	var b strings.Builder
	for {
		i := strings.Index(s, marker)
		if i < 0 {
			b.WriteString(s)
			break
		}
		j := strings.Index(s[i+len(marker):], marker)
		if j < 0 {
			b.WriteString(s)
			break
		}
		j += i + len(marker)
		b.WriteString(s[:i])
		b.WriteString(open)
		b.WriteString(s[i+len(marker) : j])
		b.WriteString(close)
		s = s[j+len(marker):]
	}
	return b.String()
}

// isSafeURL — the only link targets a rendered artifact may carry:
// http(s) absolute URLs.
func isSafeURL(u string) bool {
	return strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")
}
