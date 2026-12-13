// SPDX-License-Identifier: AGPL-3.0-only

// joblog_test.go — the job log's board context (G5, LIA-263): the
// reaper / attention job log lines carry the returned error, so a
// per-board failure that names its board is debuggable from the log
// alone (which board failed, no DB spelunking).
package logic

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// TestJobErrorsNameBoard — with an unreadable workflow the per-board
// ticks fail on exactly that board, and the error must name it.
func TestJobErrorsNameBoard(t *testing.T) {
	e := newEnv(t, model.W1Default)

	// An unreadable workflow JSON: every per-board tick on this board
	// must refuse — and the refusal must carry the board key.
	if err := store.WriteTx(e.ctx(), e.core.DB(), func(tx *sql.Tx) error {
		return store.SetBoardWorkflow(e.ctx(), tx, e.board, "{not-json")
	}); err != nil {
		t.Fatalf("corrupt workflow: %v", err)
	}

	_, err := e.core.ReapAll(e.ctx())
	if err == nil {
		t.Fatal("the reaper must fail on an unreadable workflow")
	}
	if !strings.Contains(err.Error(), e.board) {
		t.Fatalf("reaper error must name the failing board %q: %v", e.board, err)
	}

	_, err = e.core.AttentionAll(e.ctx())
	if err == nil {
		t.Fatal("the attention sweep must fail on an unreadable workflow")
	}
	if !strings.Contains(err.Error(), e.board) {
		t.Fatalf("attention error must name the failing board %q: %v", e.board, err)
	}
}
