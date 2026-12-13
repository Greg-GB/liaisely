// SPDX-License-Identifier: AGPL-3.0-only

// errcodes_test.go — the error-code reference drift guard:
// docs/error-codes.md must name every Code* constant defined in
// internal/model/model.go (forward — a code added or renamed in the model
// without its doc row is a red bar, not a silent age), and the table's
// first column carries no ghost (reverse — a code in the doc the model no
// longer defines is red too). The idiom follows docs/mapguard_test.go and
// internal/cli/configdoc_test.go: parse the source, parse the doc, compare.
package docs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"
)

// modelCodeConstants parses internal/model/model.go and collects every
// `Code*` constant as a name -> string-value map (the canonical error
// codes, §18.2). The constants are the source of truth: the doc is
// written from them, and this guard keeps the doc honest.
func modelCodeConstants(t *testing.T) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "../internal/model/model.go", nil, 0)
	if err != nil {
		t.Fatalf("parse model.go: %v", err)
	}
	out := map[string]string{}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "Code") {
					continue
				}
				if i >= len(vs.Values) {
					continue
				}
				bl, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || bl.Kind != token.STRING {
					t.Fatalf("constant %s is not a string literal (%T)", name.Name, vs.Values[i])
				}
				val, err := strconv.Unquote(bl.Value)
				if err != nil {
					t.Fatalf("unquote %s: %v", name.Name, err)
				}
				out[name.Name] = val
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("no Code* constants found in model.go")
	}
	return out
}

// errorCodesDocText reads docs/error-codes.md.
func errorCodesDocText(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("error-codes.md")
	if err != nil {
		t.Fatalf("read error-codes.md: %v", err)
	}
	return string(b)
}

// errorCodeTableFirstColumn returns the first-column values of the markdown
// table under the <!-- error-codes-table --> marker (the code values), in
// order. The header row ("Code") and the separator row ("---") are skipped.
func errorCodeTableFirstColumn(t *testing.T, doc string) []string {
	t.Helper()
	marker := "<!-- error-codes-table -->"
	i := strings.Index(doc, marker)
	if i < 0 {
		t.Fatal("error-codes.md has no <!-- error-codes-table --> marker")
	}
	rest := doc[i+len(marker):]
	var out []string
	for _, line := range strings.Split(rest, "\n") {
		tl := strings.TrimSpace(line)
		if !strings.HasPrefix(tl, "|") {
			if len(out) > 0 {
				break // the table ended
			}
			continue
		}
		cells := splitTableRow(tl)
		if len(cells) == 0 {
			continue
		}
		first := strings.TrimSpace(strings.Trim(cells[0], "` \t"))
		if first == "Code" || first == "---" || first == "" {
			continue
		}
		out = append(out, first)
	}
	return out
}

// splitTableRow splits a markdown table row on '|', dropping the empty
// leading and trailing cells a leading/trailing pipe produces.
func splitTableRow(line string) []string {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	return strings.Split(s, "|")
}

// TestErrorCodesDocIsPinned is the drift guard: the doc names every model
// code (forward — a code added or renamed without its row is red) and the
// table's first column carries no ghost (a code the model no longer
// defines is red too).
func TestErrorCodesDocIsPinned(t *testing.T) {
	codes := modelCodeConstants(t)
	doc := errorCodesDocText(t)

	// Forward: every model code value is named in the doc (backticked, as
	// the table's first column carries it).
	for name, val := range codes {
		if !strings.Contains(doc, "`"+val+"`") {
			t.Errorf("docs/error-codes.md does not name the model code %s (%s) — add its row; the guard exists to keep the reference complete", name, val)
		}
	}

	// Reverse: every first-column cell of the table is a real model code.
	real := map[string]bool{}
	for _, v := range codes {
		real[v] = true
	}
	for _, cell := range errorCodeTableFirstColumn(t, doc) {
		if !real[cell] {
			t.Errorf("the table's first column carries %q, which is not a Code* value in model.go — a ghost row; drop it", cell)
		}
	}
}
