// SPDX-License-Identifier: AGPL-3.0-only

// init_demo_test.go — white-box coverage for init --demo (M12, LIA-215).
// The contract test (demo_test.go) drives the real binary as a
// subprocess: it executes the demo code but earns the cli package no
// coverage, and the standing-bar coverage floor counts in-process
// statements only. cmdInit's demo branch is driven here too, through
// the real engine (success) and an injected failing service (the seed
// error branch — the real engine refuses no valid spec on a fresh
// board, so the branch is only reachable through the seam).
package cli

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/service"
)

func TestInitDemoInProcess(t *testing.T) {
	db := filepath.Join(t.TempDir(), "demo.db")
	a := &App{Version: "test", Agent: "test"}
	if code := a.cmdInit([]string{"--db", db, "--demo"}); code != 0 {
		t.Fatalf("init --demo: exit %d", code)
	}
	page, err := a.Svc.ListTasks(ctx(), "default", model.TaskFilter{}, 10, 0)
	if err != nil {
		t.Fatalf("task list: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("tasks = %d, want the one seeded hello task", len(page.Items))
	}
	got := page.Items[0]
	if got.Key != "LIA-1" || got.Status != string(model.RoleReady) || got.Title != helloTaskTitle {
		t.Errorf("seeded task = %+v, want LIA-1 ready with the hello title", got)
	}
	for _, want := range []string{"docs/quickstart.md", "onboarding resource"} {
		if !strings.Contains(got.Description, want) {
			t.Errorf("description missing %q: %q", want, got.Description)
		}
	}
}

// demoFakeSvc — an embedded service that fails the seed create. Only the
// two methods cmdInit calls are overridden; every other method would
// panic if reached, which is the point (cmdInit must not call them).
type demoFakeSvc struct {
	service.Service
	createTaskErr error
}

func (demoFakeSvc) CreateBoard(ctx context.Context, spec model.BoardSpec, actor string) (*model.Board, error) {
	return &model.Board{Key: spec.Key}, nil
}

func (f demoFakeSvc) CreateTask(ctx context.Context, board string, spec model.TaskSpec, actor string) (*model.Task, error) {
	return nil, f.createTaskErr
}

func TestInitDemoSeedFails(t *testing.T) {
	a := &App{
		Version: "test",
		Agent:   "test",
		Svc:     demoFakeSvc{createTaskErr: errors.New("seed create refused")},
	}
	code := a.cmdInit([]string{"--db", filepath.Join(t.TempDir(), "demo.db"), "--demo"})
	if code == 0 {
		t.Fatal("exit 0, want a failure exit (the seed create was refused)")
	}
}
