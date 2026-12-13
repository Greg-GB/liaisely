// SPDX-License-Identifier: AGPL-3.0-only

// comments_test.go — the comment point-read pin: GetComment is the
// primary-key read the wake payload's mention enrichment performs (the
// §6 no-second-round-trip) — a hit returns the row, an absent id
// returns nil without an error (the degrade, never silence).
package store_test

import (
	"context"
	"testing"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

func TestGetComment(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/comments.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	core := logic.New(db)
	board, err := core.CreateBoard(ctx, model.BoardSpec{Name: "C", Key: "c1", Prefix: "C", Workflow: model.W1Default}, "op")
	if err != nil {
		t.Fatalf("create board: %v", err)
	}
	task, err := core.CreateTask(ctx, board.Key, model.TaskSpec{Title: "the comment row"}, "op")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	comment, err := core.AddComment(ctx, board.Key, task.Key, "the body", "c1", "a1")
	if err != nil {
		t.Fatalf("add comment: %v", err)
	}

	// The hit: the row comes back whole (author, body, the mention target).
	got, err := store.GetComment(ctx, db, comment.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got == nil {
		t.Fatal("get returned nil for a stored comment")
	}
	if got.Author != "a1" || got.Body != "the body" || got.At == nil || *got.At != "c1" {
		t.Fatalf("get = %+v, want author a1, body %q, at c1", got, "the body")
	}

	// The miss: an absent id is nil without an error — the enrichment's
	// degrade path (a gone comment leaves the reason raw).
	none, err := store.GetComment(ctx, db, comment.ID+1000)
	if err != nil {
		t.Fatalf("get absent: %v", err)
	}
	if none != nil {
		t.Fatalf("get absent = %+v, want nil", none)
	}
}
