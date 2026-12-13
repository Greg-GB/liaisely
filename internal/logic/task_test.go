// SPDX-License-Identifier: AGPL-3.0-only

// task_test.go — task-read error law. See LIA-825.
package logic

import (
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// LIA-825 — a task-scoped NOT_FOUND names the board searched. On a
// multi-board deployment sharing a key prefix, a key that exists only on
// another board failed with a message that did NOT name the board — the
// operator burned time suspecting an engine bug (transient NOT_FOUND, ghost
// instances) before finding the omitted board param. The miss now says which
// board was searched, so the same key on the right board is one param away.
func TestTaskNotFoundNamesBoardSearched(t *testing.T) {
	e := newEnv(t, model.W1Default)
	// A second board: the task lives here, not on e.board.
	other := e.board + "-other"
	if _, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: other, Name: other, Prefix: "O", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create second board: %v", err)
	}
	row, err := e.core.CreateTask(e.ctx(), other, model.TaskSpec{Title: "lives on the other board"}, "setup")
	if err != nil {
		t.Fatalf("create task on the other board: %v", err)
	}
	// The key is looked up on the FIRST board — a cross-board miss. The error
	// must name the board that was searched.
	_, err = e.core.GetTask(e.ctx(), e.board, row.Key, "")
	if err == nil {
		t.Fatal("expected NOT_FOUND for a cross-board key miss")
	}
	ce, ok := model.As(err)
	if !ok || ce.Code != model.CodeNotFound {
		t.Fatalf("want NOT_FOUND, got %v", err)
	}
	if !strings.Contains(ce.Message, "not found on board "+e.board) {
		t.Fatalf("message %q does not name the board searched (%q)", ce.Message, e.board)
	}
}
