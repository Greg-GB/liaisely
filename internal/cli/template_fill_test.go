// SPDX-License-Identifier: AGPL-3.0-only

// template_fill_test.go — the CLI face's template fill (LIA-250, kept in
// the cli package: it drives the verb harness, the face-level resolution
// of `task add --template`). The shared resolver's lookup order lives in
// internal/template (M13, LIA-457 moved the package out of cli).
package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

func TestTaskAddTemplateFill(t *testing.T) {
	v := newVerbApp(t, "default")

	// The built-in feature template fills title + description + labels.
	c := v.call(t, "task", "add", "--template", "feature")
	if c.code != 0 {
		t.Fatalf("task add --template feature: exit %d: %s", c.code, c.stderr)
	}
	var task model.Task
	if err := json.Unmarshal([]byte(c.stdout), &task); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, c.stdout)
	}
	if task.Title == "" || !strings.Contains(task.Description, "Acceptance") ||
		len(task.Labels) != 1 || task.Labels[0] != "product" {
		t.Fatalf("fill: %+v", task)
	}

	// Flag values win over the template (title, description, labels).
	c = v.call(t, "task", "add", "--template", "feature",
		"--title", "the flag title", "--desc", "the flag desc", "--label", "the-flag-label")
	if c.code != 0 {
		t.Fatalf("task add with flags: exit %d: %s", c.code, c.stderr)
	}
	var task2 model.Task
	if err := json.Unmarshal([]byte(c.stdout), &task2); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, c.stdout)
	}
	if task2.Title != "the flag title" || task2.Description != "the flag desc" ||
		len(task2.Labels) != 1 || task2.Labels[0] != "the-flag-label" {
		t.Fatalf("flag precedence: %+v", task2)
	}

	// Unknown template: a validation error (non-zero exit, the envelope).
	c = v.call(t, "task", "add", "--template", "nope", "--title", "x")
	if c.code == 0 {
		t.Fatalf("unknown template must fail: %s", c.stdout)
	}
	var env model.ErrorEnvelope
	if err := json.Unmarshal([]byte(c.stderr), &env); err != nil ||
		env.Error.Code != model.CodeBadRequest {
		t.Fatalf("unknown template: code=%q (%v): %s", env.Error.Code, err, c.stderr)
	}

	// A template with no title: the title requirement still stands.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "notitle.json"),
		[]byte(`{"description":"only a description"}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	t.Setenv("LIAISELY_TEMPLATE_DIR", dir)
	c = v.call(t, "task", "add", "--template", "notitle")
	if c.code == 0 {
		t.Fatalf("template without a title must fail: %s", c.stdout)
	}
	if !strings.Contains(c.stderr, "title is required") {
		t.Fatalf("title error: %s", c.stderr)
	}
}
