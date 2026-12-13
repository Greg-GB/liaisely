// SPDX-License-Identifier: AGPL-3.0-only

// engine_law_test.go — the docs drift guards for docs/engine-law.md:
// the legal-moves matrix is pinned to the legalMoves fixture in
// internal/logic/move_test.go (the law's de facto spec), and the guard
// table's codes are pinned to the constants in internal/model/model.go,
// so the doc cannot age silently or invent a code.
package docs

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// legalMovesFixture parses the `var legalMoves` map out of
// internal/logic/move_test.go: {"from": {"to": true, ...}, ...}.
func legalMovesFixture(t *testing.T) map[string]map[string]bool {
	t.Helper()
	b, err := os.ReadFile("../internal/logic/move_test.go")
	if err != nil {
		t.Fatalf("read move_test.go: %v", err)
	}
	s := string(b)
	i := strings.Index(s, "var legalMoves")
	if i < 0 {
		t.Fatal("move_test.go has no 'var legalMoves' fixture")
	}
	end := strings.Index(s[i:], "\n}\n")
	if end < 0 {
		t.Fatal("legalMoves fixture has no closing brace")
	}
	block := s[i : i+end]
	out := map[string]map[string]bool{}
	rowRe := regexp.MustCompile(`"([a-z_]+)":\s*\{([^}]*)\}`)
	cellRe := regexp.MustCompile(`"([a-z_]+)":\s*true`)
	for _, m := range rowRe.FindAllStringSubmatch(block, -1) {
		row := map[string]bool{}
		for _, c := range cellRe.FindAllStringSubmatch(m[2], -1) {
			row[c[1]] = true
		}
		out[m[1]] = row
	}
	if len(out) == 0 {
		t.Fatal("legalMoves fixture parsed empty")
	}
	return out
}

// docMatrix parses the legal-moves table out of engine-law.md's
// "## The legal-moves matrix" section: from -> {to: legal}.
func docMatrix(t *testing.T) (map[string]map[string]bool, []string) {
	t.Helper()
	b, err := os.ReadFile("engine-law.md")
	if err != nil {
		t.Fatalf("read engine-law.md: %v", err)
	}
	s := string(b)
	i := strings.Index(s, "## The legal-moves matrix")
	if i < 0 {
		t.Fatal("engine-law.md has no '## The legal-moves matrix' section")
	}
	rest := s[i:]
	if j := strings.Index(rest[3:], "\n## "); j >= 0 {
		rest = rest[:3+j]
	}
	var cols []string
	out := map[string]map[string]bool{}
	for _, line := range strings.Split(rest, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for k := range cells {
			cells[k] = strings.TrimSpace(cells[k])
		}
		if len(cells) < 2 {
			continue
		}
		if cells[0] == "from \\ to" {
			cols = cells[1:]
			continue
		}
		if cells[0] == "---" || strings.HasPrefix(cells[0], "-") {
			continue
		}
		if len(cells) != len(cols)+1 {
			t.Errorf("matrix row %q has %d cells, header has %d", cells[0], len(cells), len(cols)+1)
			continue
		}
		row := map[string]bool{}
		for k, cell := range cells[1:] {
			switch cell {
			case "✓":
				row[cols[k]] = true
			case "—":
				// illegal: absent from the map
			default:
				t.Errorf("matrix cell %q in row %q is neither ✓ nor —", cell, cells[0])
			}
		}
		out[cells[0]] = row
	}
	if len(cols) == 0 {
		t.Fatal("matrix section has no header row")
	}
	return out, cols
}

// TestEngineLawMatrixPinnedToFixture: the doc's matrix and the test
// fixture agree in both directions — a law change that edits the fixture
// without the doc (or vice versa) is a red bar.
func TestEngineLawMatrixPinnedToFixture(t *testing.T) {
	fx := legalMovesFixture(t)
	doc, cols := docMatrix(t)

	// The column set is the fixture's status set.
	colSet := map[string]bool{}
	for _, c := range cols {
		colSet[c] = true
	}
	for status := range fx {
		if !colSet[status] {
			t.Errorf("fixture status %s has no matrix column — add it to the doc", status)
		}
	}
	for _, c := range cols {
		if _, ok := fx[c]; !ok {
			t.Errorf("matrix column %s is not a fixture status — drop the column", c)
		}
	}

	for from, row := range fx {
		docRow, ok := doc[from]
		if !ok {
			t.Errorf("fixture has status %s but the doc matrix has no row — add it", from)
			continue
		}
		for to := range row {
			if !docRow[to] {
				t.Errorf("fixture says %s -> %s is legal but the doc matrix says — ; the law changed, update the doc", from, to)
			}
		}
		for to := range docRow {
			if !row[to] {
				t.Errorf("doc matrix says %s -> %s is legal but the fixture says — ; the law changed, update the fixture", from, to)
			}
		}
	}
	for from := range doc {
		if _, ok := fx[from]; !ok {
			t.Errorf("doc matrix row %s is not a fixture status — drop the row", from)
		}
	}
}

// TestEngineLawGuardCodesReal: every model.Code* constant referenced in
// internal/logic/move.go is named in the doc's guard table, and every
// code the guard table names is a real constant value — the doc cannot
// age silently or invent a code.
func TestEngineLawGuardCodesReal(t *testing.T) {
	// Constant name -> string value, from model.go.
	mb, err := os.ReadFile("../internal/model/model.go")
	if err != nil {
		t.Fatalf("read model.go: %v", err)
	}
	values := map[string]bool{}
	constRe := regexp.MustCompile(`Code([A-Za-z]+)\s*=\s*"([A-Z_]+)"`)
	for _, m := range constRe.FindAllStringSubmatch(string(mb), -1) {
		values[m[2]] = true
	}
	if len(values) == 0 {
		t.Fatal("model.go defines no Code* constants")
	}

	// Every constant move.go references must be documented.
	mvb, err := os.ReadFile("../internal/logic/move.go")
	if err != nil {
		t.Fatalf("read move.go: %v", err)
	}
	used := map[string]bool{}
	refRe := regexp.MustCompile(`model\.Code([A-Za-z]+)`)
	for _, m := range refRe.FindAllStringSubmatch(string(mvb), -1) {
		name := "Code" + m[1]
		re := regexp.MustCompile(`\b` + name + `\s*=\s*"([A-Z_]+)"`)
		sub := re.FindStringSubmatch(string(mb))
		if sub == nil {
			t.Errorf("move.go references %s but model.go defines no such constant", name)
			continue
		}
		used[sub[1]] = true
	}

	db, err := os.ReadFile("engine-law.md")
	if err != nil {
		t.Fatalf("read engine-law.md: %v", err)
	}
	// The guard table section only.
	s := string(db)
	i := strings.Index(s, "## The guards")
	if i < 0 {
		t.Fatal("engine-law.md has no '## The guards' section")
	}
	rest := s[i:]
	if j := strings.Index(rest[3:], "\n## "); j >= 0 {
		rest = rest[:3+j]
	}
	documented := map[string]bool{}
	codeRe := regexp.MustCompile("`([A-Z][A-Z_]+)`")
	for _, m := range codeRe.FindAllStringSubmatch(rest, -1) {
		documented[m[1]] = true
	}

	for code := range used {
		if !documented[code] {
			t.Errorf("move.go refuses %s but the guard table does not name it — the doc aged", code)
		}
	}
	for code := range documented {
		if !values[code] {
			t.Errorf("guard table names %s but model.go defines no such constant — invented code", code)
		}
	}
}
