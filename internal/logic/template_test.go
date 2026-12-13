// SPDX-License-Identifier: AGPL-3.0-only

// template_test.go — the task template at the service face (M13,
// LIA-457): the engine's CreateTask resolves spec.Template through the
// injectable templateResolve (a fake here, so the law is pinned without
// a filesystem — the real resolver's lookup order is pinned in
// internal/template) and the skeleton fills the fields the spec leaves
// empty.
package logic

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/template"
)

func TestCreateTaskTemplateFillLaw(t *testing.T) {
	e := newEnv(t, model.W1Default)
	// the fake resolver: one known template, everything else unknown
	e.core.templateResolve = func(board, name string) (*template.Template, error) {
		if name != "feature" {
			return nil, fmt.Errorf("unknown template %q (built-ins: bug, feature, docs, review)", name)
		}
		return &template.Template{
			Title:       "Feature skeleton title",
			Description: "Feature skeleton description",
			Labels:      []string{"skeleton"},
		}, nil
	}

	// (1) an explicit spec field wins over the template (the flag >
	// template law at the service face)
	t1, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{
		Title: "My title", Description: "my desc", Labels: []string{"mine"},
		Template: "feature", Priority: 2,
	}, "setup")
	if err != nil {
		t.Fatalf("explicit-wins create: %v", err)
	}
	if t1.Title != "My title" || t1.Description != "my desc" || len(t1.Labels) != 1 || t1.Labels[0] != "mine" {
		t.Fatalf("explicit spec must win over the template: %+v", t1)
	}

	// (2) the empty fields are filled from the skeleton
	t2, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{Template: "feature", Priority: 2}, "setup")
	if err != nil {
		t.Fatalf("skeleton create: %v", err)
	}
	if t2.Title != "Feature skeleton title" || t2.Description != "Feature skeleton description" ||
		len(t2.Labels) != 1 || t2.Labels[0] != "skeleton" {
		t.Fatalf("skeleton did not fill the empty fields: %+v", t2)
	}

	// (3) an unknown template is a named refusal (BAD_REQUEST) — never a
	// silent raw create
	_, err = e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{Title: "x", Template: "nope", Priority: 2}, "setup")
	if e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("unknown template refusal must be BAD_REQUEST, got: %v", err)
	}
	if !strings.Contains(err.Error(), "unknown template") {
		t.Fatalf("refusal must name the template problem: %q", err)
	}
}
