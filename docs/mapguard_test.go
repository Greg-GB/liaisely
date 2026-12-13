// SPDX-License-Identifier: AGPL-3.0-only

// mapguard_test.go — the docs drift guards (LIA-622): the architecture
// package map and the docs index pin the tree they describe, so a package
// added (or dropped) without its row is a red bar, not a silent age.
package docs

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// packageMapRows returns the first cell (the package name) of every table
// row in the "## Package map" section of docs/architecture.md.
func packageMapRows(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile("architecture.md")
	if err != nil {
		t.Fatalf("read architecture.md: %v", err)
	}
	s := string(b)
	i := strings.Index(s, "## Package map")
	if i < 0 {
		t.Fatal("architecture.md has no '## Package map' section")
	}
	rest := s[i+len("## Package map"):]
	if j := strings.Index(rest, "\n## "); j >= 0 {
		rest = rest[:j]
	}
	var rows []string
	for _, line := range strings.Split(rest, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "| `") {
			continue
		}
		rest := line[3:] // after the "| `"
		if end := strings.Index(rest, "`"); end > 0 {
			rows = append(rows, rest[:end])
		}
	}
	if len(rows) == 0 {
		t.Fatal("the Package map section has no table rows")
	}
	return rows
}

func realPackages(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir("../internal")
	if err != nil {
		t.Fatalf("read internal/: %v", err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, "internal/"+e.Name())
		}
	}
	return out
}

// TestArchitectureListsEveryPackage: the map and the tree agree in both
// directions — a new internal/* package without its row is a miss, and a
// row for a package that no longer exists is a ghost (the dispatcher
// channels subpackage is a legitimate extra row, not a ghost).
func TestArchitectureListsEveryPackage(t *testing.T) {
	rows := packageMapRows(t)
	listed := map[string]bool{}
	for _, r := range rows {
		listed[r] = true
	}
	for _, p := range realPackages(t) {
		if !listed[p] {
			t.Errorf("internal package %s has no Package map row — the map ages silently without this guard", p)
		}
	}
	for _, r := range rows {
		if strings.HasPrefix(r, "internal/") {
			if _, err := os.Stat("../" + r + "/"); err != nil {
				t.Errorf("Package map row %s names a package that no longer exists — drop the row", r)
			}
		}
	}
}

// TestIndexListsEveryDoc: every docs/*.md carries a docs/INDEX.md row (the
// docs law: a doc without a row is not done) and every row names a doc
// that exists.
func TestIndexListsEveryDoc(t *testing.T) {
	b, err := os.ReadFile("INDEX.md")
	if err != nil {
		t.Fatalf("read INDEX.md: %v", err)
	}
	rows := map[string]bool{}
	re := regexp.MustCompile("\\[`([^`]+\\.md)`\\]")
	for _, m := range re.FindAllSubmatch(b, -1) {
		rows[string(m[1])] = true
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read docs/: %v", err)
	}
	var onDisk []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") || e.Name() == "INDEX.md" {
			continue
		}
		onDisk = append(onDisk, e.Name())
		if !rows[e.Name()] {
			t.Errorf("docs/%s has no INDEX.md row — a doc without a row is not done", e.Name())
		}
	}
	sort.Strings(onDisk)
	for name := range rows {
		if name == "INDEX.md" {
			continue
		}
		if _, err := os.Stat(name); err != nil {
			t.Errorf("INDEX.md row for %s names a doc that does not exist", name)
		}
	}
}
