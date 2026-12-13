// SPDX-License-Identifier: AGPL-3.0-only

// render_test.go — the artifact markdown renderer (M13, LIA-312): the
// documented subset, and the escape-first safety law (input that looks
// like HTML or a script stays inert text; the only tags in the output
// are the ones render.go writes).
package markdown

import (
	"strings"
	"testing"
)

func TestRenderBlocks(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"# one\n", "<h1>one</h1>\n"},
		{"### three\n", "<h3>three</h3>\n"},
		{"###### six\n", "<h6>six</h6>\n"},
		{"####### seven\n", "<p>####### seven</p>\n"}, // seven hashes is not a heading
		{"plain paragraph\n", "<p>plain paragraph</p>\n"},
		{"line one\nline two\n", "<p>line one<br>line two</p>\n"},
		{"para\n\npara two\n", "<p>para</p>\n<p>para two</p>\n"},
		{"---\n", "<hr>\n"},
		{"***\n", "<hr>\n"},
		{"=====\n", "<hr>\n"},
		{"--\n", "<p>--</p>\n"}, // too short for a break
		{"> quoted\n", "<blockquote>quoted</blockquote>\n"},
		{"> line one\n> line two\n", "<blockquote>line one<br>line two</blockquote>\n"},
		{"- a\n- b\n", "<ul>\n<li>a</li>\n<li>b</li>\n</ul>\n"},
		{"* x\n+ y\n", "<ul>\n<li>x</li>\n<li>y</li>\n</ul>\n"},
		{"1. first\n2. second\n", "<ol>\n<li>first</li>\n<li>second</li>\n</ol>\n"},
		{"10. tenth\n", "<ol>\n<li>tenth</li>\n</ol>\n"},
		{"code:\n```\nraw <html> stays\n```\n", "<p>code:</p>\n<pre><code>raw &lt;html&gt; stays</code></pre>\n"},
		{"```\nno close fence\n", "<pre><code>no close fence</code></pre>\n"},
		{"\n\n\n", ""},
		{"", ""},
	}
	for i, tc := range cases {
		if got := Render(tc.in); got != tc.want {
			t.Errorf("case %d: Render(%q) = %q, want %q", i, tc.in, got, tc.want)
		}
	}
}

func TestRenderInline(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"**bold**\n", "<p><strong>bold</strong></p>\n"},
		{"*ital*\n", "<p><em>ital</em></p>\n"},
		{"`code` span\n", "<p><code>code</code> span</p>\n"},
		{"`no **markup** in code`\n", "<p><code>no **markup** in code</code></p>\n"},
		{"[link](https://example.com)\n", "<p><a href=\"https://example.com\">link</a></p>\n"},
		{"[bad](javascript:alert(1))\n", "<p>[bad](javascript:alert(1))</p>\n"}, // not http(s): literal
		{"[no url](notaurl)\n", "<p>[no url](notaurl)</p>\n"},
		{"[**bold link**](https://x.io/y)\n", "<p><a href=\"https://x.io/y\"><strong>bold link</strong></a></p>\n"},
		{"unclosed [bracket\n", "<p>unclosed [bracket</p>\n"},
		{"mixed **b** and *i* and `c`\n", "<p>mixed <strong>b</strong> and <em>i</em> and <code>c</code></p>\n"},
	}
	for i, tc := range cases {
		if got := Render(tc.in); got != tc.want {
			t.Errorf("case %d: Render(%q) = %q, want %q", i, tc.in, got, tc.want)
		}
	}
}

// TestRenderEscapeFirst — the safety law: hostile input must come out as
// inert escaped text. The check is the tag vocabulary: every '<' in the
// output opens one of the elements render.go writes (escape-first makes
// anything else impossible — hostile markup arrives as &lt;...&gt; text).
func TestRenderEscapeFirst(t *testing.T) {
	hostile := strings.Join([]string{
		"<script>alert(1)</script>",
		`<img src=x onerror="alert(1)">`,
		"<a href='javascript:alert(1)'>click</a>",
		"**<b onclick=alert(1)>bold</b>**",
		"[steal](https://ok.example/?a=1&b=2)",
	}, "\n")
	got := Render(hostile)
	allowed := map[string]bool{
		"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
		"p": true, "pre": true, "code": true, "ul": true, "ol": true, "li": true,
		"blockquote": true, "hr": true, "a": true, "strong": true, "em": true,
		"br": true,
	}
	for i := 0; i < len(got); i++ {
		if got[i] != '<' {
			continue
		}
		start := i + 1
		if start < len(got) && got[start] == '/' { // a closing tag
			start++
		}
		j := start
		for j < len(got) && isAlphaName(got[j]) {
			j++
		}
		name := got[start:j]
		if name == "" || !allowed[name] {
			t.Fatalf("a tag outside the vocabulary escaped: %q in %s", name, got)
		}
		i = j - 1
		if name == "" || !allowed[name] {
			t.Fatalf("a tag outside the vocabulary escaped: %q in %s", name, got)
		}
		i = j - 1
	}
	// The hostile script line is inert escaped text.
	if !strings.Contains(got, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Errorf("the script line must be escaped text: %s", got)
	}
	// The only live anchor is the safe one, its href escaped exactly once.
	if strings.Count(got, "<a ") != 1 ||
		!strings.Contains(got, `<a href="https://ok.example/?a=1&amp;b=2">steal</a>`) {
		t.Errorf("the safe link must be the only anchor, href escaped once: %s", got)
	}
}

// isAlphaName — a tag-name byte (the vocabulary scan).
func isAlphaName(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}
