// SPDX-License-Identifier: AGPL-3.0-only

// template_test.go — the task templates (LIA-250, the package moved
// out of cli by M13/LIA-457): the shape law on load, the lookup chain
// (operator dir > per-board dir > embedded built-ins), the name law.
// The face-level fill semantics (flag > template) are pinned in the
// cli package (template_fill_test.go); the service-face law in
// internal/logic (template_test.go).
package template

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseTemplateShapeLaw(t *testing.T) {
	tmpl, err := ParseTemplate([]byte(`{"title":"t","description":"d","labels":["a","b"]}`))
	if err != nil || tmpl.Title != "t" || tmpl.Description != "d" ||
		len(tmpl.Labels) != 2 || tmpl.Labels[0] != "a" {
		t.Fatalf("valid: err=%v tmpl=%+v", err, tmpl)
	}
	// Absent fields are legal (a labels-only template).
	tmpl, err = ParseTemplate([]byte(`{"labels":["x"]}`))
	if err != nil || len(tmpl.Labels) != 1 || tmpl.Labels[0] != "x" {
		t.Fatalf("labels only: err=%v tmpl=%+v", err, tmpl)
	}
	for _, bad := range []string{
		`{"title":"t","unknown":1}`, // unknown key
		`{"title":1}`,               // wrong type
		`{"labels":"a"}`,            // labels not an array
		`{"labels":["a",1]}`,        // element not a string
		`["t"]`,                     // not an object
		`{`,                         // invalid JSON
	} {
		if _, err := ParseTemplate([]byte(bad)); err == nil {
			t.Fatalf("shape %s: want an error, got nil", bad)
		}
	}
}

func TestLoadTemplateBuiltins(t *testing.T) {
	for _, name := range []string{"bug", "feature", "docs", "review"} {
		tmpl, err := Resolve("b", name)
		if err != nil || tmpl.Description == "" || tmpl.Title == "" {
			t.Fatalf("builtin %s: err=%v tmpl=%+v", name, err, tmpl)
		}
	}
	if _, err := Resolve("b", "nope"); err == nil {
		t.Fatal("unknown template: want a validation error")
	}
	for _, name := range []string{"a/b", "../x", "UPPER", "a b", "", "a.b"} {
		if _, err := Resolve("b", name); err == nil {
			t.Fatalf("name %q: want a validation error", name)
		}
	}
}

func TestLoadTemplateOperatorDirWins(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "feature.json"),
		[]byte(`{"title":"from operator dir","labels":["env"]}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	t.Setenv("LIAISELY_TEMPLATE_DIR", dir)
	tmpl, err := Resolve("b", "feature")
	if err != nil || tmpl.Title != "from operator dir" || len(tmpl.Labels) != 1 {
		t.Fatalf("operator dir: err=%v tmpl=%+v", err, tmpl)
	}
	// A name absent from the operator dir falls through to the built-in.
	tmpl, err = Resolve("b", "bug")
	if err != nil || tmpl.Labels == nil || tmpl.Labels[0] != "bug" {
		t.Fatalf("fall-through: err=%v tmpl=%+v", err, tmpl)
	}
	// An ill-shaped operator file is a validation error (not skipped).
	if err := os.WriteFile(filepath.Join(dir, "bug.json"), []byte(`{"x":1}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := Resolve("b", "bug"); err == nil {
		t.Fatal("ill-shaped operator file: want a validation error")
	}
}

func TestLoadTemplateBoardDir(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	boardDir := filepath.Join(cfg, "liaisely", "boards", "myb", "templates")
	if err := os.MkdirAll(boardDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(boardDir, "feature.json"),
		[]byte(`{"title":"from board dir"}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	tmpl, err := Resolve("myb", "feature")
	if err != nil || tmpl.Title != "from board dir" {
		t.Fatalf("board dir: err=%v tmpl=%+v", err, tmpl)
	}
	// Another board does not see myb's templates (the built-in wins).
	tmpl, err = Resolve("other", "feature")
	if err != nil || strings.Contains(tmpl.Title, "board dir") {
		t.Fatalf("other board: err=%v tmpl=%+v", err, tmpl)
	}
}
