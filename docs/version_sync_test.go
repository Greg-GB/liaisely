// SPDX-License-Identifier: AGPL-3.0-only

// version_sync_test.go — the release-version guard: every version carrier
// (web, pi and opencode-plugin package.json + package-lock.json, hermes
// plugin.yaml + pyproject.toml) carries ONE version. The Go binary's version
// is the git tag (-X main.tag) and is not checked here — the hermetic law:
// no git state in tests. Carriers drift silently (v0.1.1/v0.1.2 shipped while
// every carrier said 0.1.0); ./bump-version.sh moves them together, this
// test turns any future drift into a red bar at every push and in CI.
package docs

import (
	"os"
	"regexp"
	"testing"
)

// The root "name" line is immediately followed by the root "version" line in
// package.json and in lockfileVersion-3 locks (the root and the "" package
// entry — both carry the release version). Anchoring on the name keeps
// dependency versions out of the match.
var jsonVersionRe = regexp.MustCompile(`"name": "liaisely[^"]*",\n\s*"version": "([^"]+)"`)

var yamlVersionRe = regexp.MustCompile(`(?m)^version:\s*(\S+)`)
var tomlVersionRe = regexp.MustCompile(`(?m)^version\s*=\s*"([^"]+)"`)

func carrierVersion(t *testing.T, path string, re *regexp.Regexp) string {
	t.Helper()
	b, err := os.ReadFile("../" + path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	m := re.FindSubmatch(b)
	if m == nil {
		t.Fatalf("%s: no version field found — carrier moved? run ./bump-version.sh", path)
	}
	return string(m[1])
}

func TestVersionCarriersAgree(t *testing.T) {
	carriers := []struct {
		path string
		re   *regexp.Regexp
	}{
		{"web/package.json", jsonVersionRe},
		{"web/package-lock.json", jsonVersionRe},
		{"pi/package.json", jsonVersionRe},
		{"pi/package-lock.json", jsonVersionRe},
		{"opencode-plugin/package.json", jsonVersionRe},
		{"opencode-plugin/package-lock.json", jsonVersionRe},
		{"hermes/plugin.yaml", yamlVersionRe},
		{"hermes/pyproject.toml", tomlVersionRe},
	}

	want := ""
	for _, c := range carriers {
		got := carrierVersion(t, c.path, c.re)
		if want == "" {
			want = got
		} else if got != want {
			t.Errorf("version drift: %s carries %s, expected %s — run ./bump-version.sh %s",
				c.path, got, want, want)
		}
	}
}
