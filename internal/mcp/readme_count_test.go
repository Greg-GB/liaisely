// SPDX-License-Identifier: AGPL-3.0-only

// readme_count_test.go — the README tool-count pin (LIA-597): the
// count prose drifted once (the §8 public-readiness debt — the README
// said 15 where the surface had moved on). Every "N tools" number in
// README.md must name the registered MCP surface or the Hermes provider
// surface, and the "N of the M" claim must name the pair (provider,
// MCP). A deliberately drifted count goes red before the merge.
package mcp

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestREADMEToolCountsMatchTheSurface(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}

	h := New(nil, "", "", "test", nil)
	h.Server()
	mcpN := len(h.ToolNames())
	hermesN := hermesProviderToolCount(t)
	if mcpN == 0 || hermesN == 0 {
		t.Fatalf("surface counts read zero (mcp %d, hermes %d) — the parse moved", mcpN, hermesN)
	}

	// The prose wraps lines; flatten so "26\n  tools" is one phrase.
	src := strings.ReplaceAll(string(readme), "\n", " ")

	allowed := map[int]bool{mcpN: true, hermesN: true}
	countRe := regexp.MustCompile(`(\d+)\s+tools\b`)
	pairsRe := regexp.MustCompile(`(\d+)\s+of\s+the\s+(\d+)\s+tools\b`)
	mentionedMCP := false
	for _, m := range countRe.FindAllStringSubmatch(src, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatalf("bad count %q: %v", m[0], err)
		}
		if !allowed[n] {
			t.Errorf("README claims %d tools — the surface is %d MCP / %d Hermes", n, mcpN, hermesN)
		}
		if n == mcpN {
			mentionedMCP = true
		}
	}
	for _, m := range pairsRe.FindAllStringSubmatch(src, -1) {
		a, _ := strconv.Atoi(m[1])
		b, _ := strconv.Atoi(m[2])
		if a != hermesN || b != mcpN {
			t.Errorf("README claims %d of the %d tools — the surface is %d of the %d", a, b, hermesN, mcpN)
		}
	}
	if !mentionedMCP {
		t.Errorf("README names no occurrence of the %d-tool MCP surface", mcpN)
	}
}

// hermesProviderToolCount counts the registration entries of
// hermes/provider.py's build_tools return list: the 8-space-indented
// ("name", lines between the list's "return [" and its closing "]".
func hermesProviderToolCount(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "hermes", "provider.py"))
	if err != nil {
		t.Fatalf("read hermes/provider.py: %v", err)
	}
	src := string(b)
	start := strings.Index(src, "\n    return [")
	if start < 0 {
		t.Fatalf("build_tools return list not found in hermes/provider.py")
	}
	rest := src[start:]
	end := strings.Index(rest, "\n    ]")
	if end < 0 {
		t.Fatalf("build_tools return list has no closing bracket")
	}
	re := regexp.MustCompile(`(?m)^        \("[a-z_]+",$`)
	return len(re.FindAllString(rest[:end], -1))
}
