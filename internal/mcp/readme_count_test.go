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

// TestIntegrationCountClaimsMatchTheSurface pins the count claims on the
// integration surfaces the way the root README is pinned above:
// pi/README.md's "N-tool MCP face" must name the MCP surface, and the
// hermes manifests (plugin.yaml, pyproject.toml, provider.py's prose)
// must name the Hermes provider surface. The two drifted once each —
// pi/README said 36 where the MCP face is 37; plugin.yaml said 24 where
// the provider surface is 25 — and nothing caught either. A deliberately
// drifted count goes red before the merge.
func TestIntegrationCountClaimsMatchTheSurface(t *testing.T) {
	h := New(nil, "", "", "test", nil)
	h.Server()
	mcpN := len(h.ToolNames())
	hermesN := hermesProviderToolCount(t)
	if mcpN == 0 || hermesN == 0 {
		t.Fatalf("surface counts read zero (mcp %d, hermes %d) — the parse moved", mcpN, hermesN)
	}

	// pi/README.md: the hyphenated claim names the MCP face, so it must
	// be the MCP count exactly; any other count claim must still name one
	// of the two real surfaces.
	pi, err := os.ReadFile(filepath.Join("..", "..", "pi", "README.md"))
	if err != nil {
		t.Fatalf("read pi/README.md: %v", err)
	}
	piSrc := strings.ReplaceAll(string(pi), "\n", " ")
	faceRe := regexp.MustCompile(`(\d+)-tool\s+MCP\b`)
	if len(faceRe.FindAllStringSubmatch(piSrc, -1)) == 0 {
		t.Errorf("pi/README.md names no N-tool MCP face claim — the pin lost its target")
	}
	for _, m := range faceRe.FindAllStringSubmatch(piSrc, -1) {
		n, _ := strconv.Atoi(m[1])
		if n != mcpN {
			t.Errorf("pi/README.md claims a %d-tool MCP face — the MCP surface is %d", n, mcpN)
		}
	}
	countRe := regexp.MustCompile(`(\d+)\s+tools\b`)
	hyphenRe := regexp.MustCompile(`(\d+)-tool\b`)
	for _, m := range countRe.FindAllStringSubmatch(piSrc, -1) {
		n, _ := strconv.Atoi(m[1])
		if n != mcpN && n != hermesN {
			t.Errorf("pi/README.md claims %d tools — the surfaces are %d MCP / %d Hermes", n, mcpN, hermesN)
		}
	}
	for _, m := range hyphenRe.FindAllStringSubmatch(piSrc, -1) {
		n, _ := strconv.Atoi(m[1])
		if n != mcpN && n != hermesN {
			t.Errorf("pi/README.md claims a %d-tool surface — the surfaces are %d MCP / %d Hermes", n, mcpN, hermesN)
		}
	}

	// The hermes manifests: every count claim names the Hermes provider
	// surface exactly (all three describe the plugin face; none names the
	// MCP surface). provider.py's own prose is included — the build_tools
	// list this package already parses is the count's source of truth.
	for _, path := range []string{
		filepath.Join("..", "..", "hermes", "plugin.yaml"),
		filepath.Join("..", "..", "hermes", "pyproject.toml"),
		filepath.Join("..", "..", "hermes", "provider.py"),
	} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		src := strings.ReplaceAll(string(b), "\n", " ")
		for _, m := range countRe.FindAllStringSubmatch(src, -1) {
			n, _ := strconv.Atoi(m[1])
			if n != hermesN {
				t.Errorf("%s claims %d tools — the Hermes provider surface is %d", path, n, hermesN)
			}
		}
		for _, m := range hyphenRe.FindAllStringSubmatch(src, -1) {
			n, _ := strconv.Atoi(m[1])
			if n != hermesN {
				t.Errorf("%s claims a %d-tool surface — the Hermes provider surface is %d", path, n, hermesN)
			}
		}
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
