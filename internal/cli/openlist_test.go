// SPDX-License-Identifier: AGPL-3.0-only

// openlist_test.go — the open-only list-read default (LIA-1270) through
// the CLI face. The engine law is pinned at the logic layer
// (internal/logic/openlist_test.go); this test pins the FACE: the
// default `task list` excludes the terminal (end-role) row, and
// --include-terminal opts out to the all-rows behavior.

package cli_test

import (
	"path/filepath"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

func taskTitles(items []model.Task) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Title)
	}
	return out
}

func TestTaskListOpenOnlyLocal(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "openlist.db")
	const agent = "list-agent"

	runOK(t, nil, nil, "init", "--db", db)
	var openTask model.Task
	runOK(t, nil, &openTask, "task", "add", "--db", db, "--agent", agent, "--title", "open-task")
	var termTask model.Task
	runOK(t, nil, &termTask, "task", "add", "--db", db, "--agent", agent, "--title", "terminal-task")

	// Walk the terminal row to cancelled: the only route the move gate
	// allows is backlog -> ready -> claim -> end.
	runOK(t, nil, nil, "task", "move", "--db", db, "--agent", agent, termTask.Key, "--to", "ready")
	runOK(t, nil, nil, "task", "claim", "--db", db, "--agent", "bob", termTask.Key)
	runOK(t, nil, nil, "task", "move", "--db", db, "--agent", "bob", termTask.Key, "--to", "cancelled", "--note", "no longer needed")

	// The default read (the new law): the terminal row is excluded.
	var defPage struct {
		Items []model.Task `json:"items"`
	}
	runOK(t, nil, &defPage, "task", "list", "--db", db)
	if len(defPage.Items) != 1 || defPage.Items[0].Key != openTask.Key {
		t.Fatalf("default list = %v, want only the open row %s", taskTitles(defPage.Items), openTask.Key)
	}

	// The opt-out: --include-terminal restores the all-rows behavior.
	var allPage struct {
		Items []model.Task `json:"items"`
	}
	runOK(t, nil, &allPage, "task", "list", "--db", db, "--include-terminal")
	if len(allPage.Items) != 2 {
		t.Fatalf("include-terminal list = %v, want both rows", taskTitles(allPage.Items))
	}
}
