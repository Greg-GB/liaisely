// SPDX-License-Identifier: AGPL-3.0-only

// limits_test.go — U17: authoring limits, creation-status rules, and list
// pagination. See plan §25.1.
package logic

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

func TestU17AuthoringLimits(t *testing.T) {
	e := newEnv(t, model.W1Default)
	var err error
	mk := func(mutate func(*model.TaskSpec)) (*model.Task, error) {
		spec := model.TaskSpec{Title: "ok title"}
		if mutate != nil {
			mutate(&spec)
		}
		return e.core.CreateTask(e.ctx(), e.board, spec, "a")
	}
	// check expects CreateTask to fail with the given canonical code.
	check := func(want, what string, mutate func(*model.TaskSpec)) {
		t.Helper()
		if _, err = mk(mutate); err == nil {
			t.Fatalf("%s: expected an error, got success", what)
		}
		if code := e.code(t, err); code != want {
			t.Fatalf("%s: got %s", what, code)
		}
	}

	// Title: required, at most MaxTitleLen (500) chars.
	check(model.CodeBadRequest, "empty title", func(s *model.TaskSpec) { s.Title = "   " })
	check(model.CodeBadRequest, "oversize title", func(s *model.TaskSpec) { s.Title = strings.Repeat("x", MaxTitleLen+1) })
	if _, err = mk(func(s *model.TaskSpec) { s.Title = strings.Repeat("x", MaxTitleLen) }); err != nil {
		t.Fatalf("a MaxTitleLen title must be accepted: %v", err)
	}

	// Description: at most MaxInputLen (64KB) bytes (M13, LIA-318).
	check(model.CodeBadRequest, "oversize description", func(s *model.TaskSpec) { s.Description = strings.Repeat("d", MaxInputLen+1) })
	if _, err = mk(func(s *model.TaskSpec) { s.Description = strings.Repeat("d", MaxInputLen) }); err != nil {
		t.Fatalf("a MaxInputLen description must be accepted: %v", err)
	}

	// Priority: 0..5.
	check(model.CodeBadRequest, "priority -1", func(s *model.TaskSpec) { s.Priority = -1 })
	check(model.CodeBadRequest, "priority 6", func(s *model.TaskSpec) { s.Priority = 6 })
	if _, err = mk(func(s *model.TaskSpec) { s.Priority = 0 }); err != nil {
		t.Fatalf("priority 0 must be accepted: %v", err)
	}
	if _, err = mk(func(s *model.TaskSpec) { s.Priority = 5 }); err != nil {
		t.Fatalf("priority 5 must be accepted: %v", err)
	}

	// References: parent and blockers must exist; blocker == parent is a
	// one-step cycle.
	check(model.CodeNotFound, "missing parent", func(s *model.TaskSpec) { s.Parent = "T-999" })
	check(model.CodeNotFound, "missing blocker", func(s *model.TaskSpec) { s.BlockedBy = []string{"T-999"} })
	parent := e.add(t, "parent", nil).Key
	check(model.CodeBadRequest, "blocker == parent", func(s *model.TaskSpec) {
		s.Parent = parent
		s.BlockedBy = []string{parent}
	})

	// Creation status: only the start or ready role is an entry.
	check(model.CodeForbiddenTransition, "create in in_progress", func(s *model.TaskSpec) { s.Status = "in_progress" })
	check(model.CodeForbiddenTransition, "create in review", func(s *model.TaskSpec) { s.Status = "review" })
}

func TestU17CreateInReady(t *testing.T) {
	e := newEnv(t, model.W1Default)
	var err error
	blocker := e.add(t, "blocker", nil).Key

	// A task created directly in the ready role must already be unblocked.
	if _, err = e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{
		Title: "early", Status: "ready", BlockedBy: []string{blocker},
	}, "a"); err == nil {
		t.Fatal("a ready task with a live blocker must be refused")
	} else if code := e.code(t, err); code != model.CodeNotReady {
		t.Fatalf("live blocker: got %s", code)
	}
	// ... and one without blockers is fine.
	if out, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{
		Title: "unblocked", Status: "ready",
	}, "a"); err != nil || out.Status != "ready" {
		t.Fatalf("ready create: %+v err=%v", out, err)
	}
	// Unknown status key is a request error.
	if _, err = e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{Title: "x", Status: "bogus"}, "a"); err == nil {
		t.Fatal("unknown status accepted")
	} else if code := e.code(t, err); code != model.CodeBadRequest {
		t.Fatalf("unknown status: got %s", code)
	}
}

// U17 — pagination: limit 0 → default 50; limit > 200 clamps to 200; the
// cursor is an offset walked page by page; the last page has no cursor.
func TestU17ListPagination(t *testing.T) {
	e := newEnv(t, model.W1Default)
	for i := 0; i < 205; i++ {
		e.add(t, fmt.Sprintf("task %03d", i), nil)
	}

	// Default limit.
	page, err := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{}, 0, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Items) != DefaultListLimit {
		t.Fatalf("default limit: got %d want %d", len(page.Items), DefaultListLimit)
	}
	if page.NextCursor == nil || *page.NextCursor != "50" {
		t.Fatalf("first cursor: %+v", page.NextCursor)
	}

	// Max clamp.
	if page, err = e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{}, 500, 0); err != nil {
		t.Fatalf("list: %v", err)
	} else if len(page.Items) != MaxListLimit {
		t.Fatalf("clamped limit: got %d want %d", len(page.Items), MaxListLimit)
	}

	// Cursor walk (all tasks share priority/created, so order is by id).
	p1, _ := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{}, 2, 0)
	if len(p1.Items) != 2 || p1.NextCursor == nil || *p1.NextCursor != "2" {
		t.Fatalf("page 1: %+v", p1)
	}
	p2, _ := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{}, 2, 2)
	if len(p2.Items) != 2 || p2.NextCursor == nil || *p2.NextCursor != "4" {
		t.Fatalf("page 2: %+v", p2)
	}
	if p1.Items[0].ID == p2.Items[0].ID {
		t.Fatal("pages overlap")
	}
	// Tail page: one item, no cursor.
	pLast, _ := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{}, 2, 204)
	if len(pLast.Items) != 1 || pLast.NextCursor != nil {
		t.Fatalf("tail page: %+v", pLast)
	}
	// A cursor past the end is an empty page.
	pEnd, _ := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{}, 2, 205)
	if len(pEnd.Items) != 0 || pEnd.NextCursor != nil {
		t.Fatalf("past the end: %+v", pEnd)
	}
}

func TestU17ListFilter(t *testing.T) {
	e := newEnv(t, model.W1Default)
	a := e.add(t, "alpha", func(s *model.TaskSpec) { s.Labels = []string{"x"} }).Key
	e.add(t, "beta", nil)
	e.move(t, a, "ready", "", "alice")

	if page, _ := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{Status: "ready"}, 0, 0); len(page.Items) != 1 || page.Items[0].Key != a {
		t.Fatalf("status filter: %+v", page.Items)
	}
	if page, _ := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{Label: "x"}, 0, 0); len(page.Items) != 1 || page.Items[0].Key != a {
		t.Fatalf("label filter: %+v", page.Items)
	}
	// Nobody is assigned yet (ready tasks are unclaimed).
	if page, _ := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{Assignee: "alice"}, 0, 0); len(page.Items) != 0 {
		t.Fatalf("assignee filter: %+v", page.Items)
	}
	// Parent filter: the child list of a parent.
	parent := e.add(t, "parent", nil).Key
	child := e.add(t, "child", func(s *model.TaskSpec) { s.Parent = parent }).Key
	if page, _ := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{Parent: parent}, 0, 0); len(page.Items) != 1 || page.Items[0].Key != child {
		t.Fatalf("parent filter: %+v", page.Items)
	}
}
