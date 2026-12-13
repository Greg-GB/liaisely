// SPDX-License-Identifier: AGPL-3.0-only

package ghpoll

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// TestDiffBoundLiveBoardOverride — M13, LIA-577: the diff-bound gate
// resolves its bound LIVE per evaluation, with the precedence board
// override > startup env (the base) > documented constant. The same
// over-bound PR flips refused→allowed the moment the board bound is
// raised — and back — with no restart and no policy rebuild (the AC4
// pin).
func TestDiffBoundLiveBoardOverride(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "live-bound.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	core := logic.New(db)
	ctx := context.Background()
	if _, err := core.CreateBoard(ctx, model.BoardSpec{
		Key: "bd", Name: "bd", Prefix: "BD", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create board: %v", err)
	}

	// The base: the startup env resolution (an operator bound of
	// 5 files, as if from LIAISELY_AUTO_MERGE_MAX_FILES).
	g := diffBoundFilesGate{db: db, baseFiles: 5}
	// The same over-bound PR under evaluation throughout: 10 files
	// changed, 400 diff lines.
	in := &GateInput{Board: "bd", Pull: &Pull{ChangedFiles: 10, Additions: 200, Deletions: 200}}

	// 1. No board override: the base applies — refused (10 > 5).
	ok, why := g.Eval(ctx, in)
	if ok || !strings.Contains(why, "diff over the file bound (10 > 5)") {
		t.Fatalf("base bound: got (%v, %q), want a file-bound refusal", ok, why)
	}

	// 2. Live write raises the board bound (the operator surface,
	// operator class) — the SAME evaluation input now passes.
	b, err := core.SetAutoMergeBounds(ctx, "bd", 12, 500, "setup", model.CallerOperator)
	if err != nil {
		t.Fatalf("set bounds: %v", err)
	}
	if b.AutoMergeMaxFiles != 12 || b.AutoMergeMaxLines != 500 {
		t.Fatalf("board did not carry the written bounds: %+v", b)
	}
	ok, why = g.Eval(ctx, in)
	if !ok {
		t.Fatalf("board override must apply live, got: %q", why)
	}

	// 3. Live write lowers the board bound below the diff — refused
	// again, with the bound naming the new value (2 files).
	if _, err := core.SetAutoMergeBounds(ctx, "bd", 2, 0, "setup", model.CallerOperator); err != nil {
		t.Fatalf("lower bounds: %v", err)
	}
	ok, why = g.Eval(ctx, in)
	if ok || !strings.Contains(why, "diff over the file bound (10 > 2)") {
		t.Fatalf("lowered bound: got (%v, %q), want a file-bound refusal at 2", ok, why)
	}

	// 4. The override is board-scoped: another board (no override)
	// still runs the base — the write touched only "bd".
	other := &GateInput{Board: "none", Pull: &Pull{ChangedFiles: 10, Additions: 10, Deletions: 10}}
	// "none" has no row: the read falls back to the base (5 files)
	// — 10 > 5, refused, proving the read errors degrade to the base
	// (never past it).
	ok, why = g.Eval(ctx, other)
	if ok || !strings.Contains(why, "diff over the file bound") {
		t.Fatalf("unknown board: got (%v, %q), want the base refusal", ok, why)
	}

	// 5. The class law: the agent class is refused, operator passes.
	if _, err := core.SetAutoMergeBounds(ctx, "bd", 1, 1, "agent", model.CallerAgent); err == nil {
		t.Fatal("agent-class write must be refused")
	}
}

// TestLineBoundLiveBoardOverride — the line-bound half of the live
// override law: the line count resolves LIVE per evaluation with the
// same precedence (board override > startup env > documented
// constant). The count is the NON-TEST line count (the owner's
// decision (a) on the line bound): the same over-bound PR flips
// refused→allowed→refused as the board bound moves, with no restart
// and no policy rebuild.
func TestLineBoundLiveBoardOverride(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "live-bound-lines.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	core := logic.New(db)
	ctx := context.Background()
	if _, err := core.CreateBoard(ctx, model.BoardSpec{
		Key: "bd", Name: "bd", Prefix: "BD", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create board: %v", err)
	}

	// The base: the startup env resolution (an operator bound of
	// 50 lines, as if from LIAISELY_AUTO_MERGE_MAX_LINES).
	g := diffBoundLinesGate{db: db, baseLines: 50}
	// The same PR under evaluation throughout: 100 non-test lines
	// (the per-file split sums to the cumulative — a no-test PR).
	in := &GateInput{
		Board: "bd",
		Pull:  &Pull{ChangedFiles: 2, Additions: 60, Deletions: 40},
		Files: []logic.FileDelta{
			{Path: "a.go", Additions: 60, Deletions: 40},
			{Path: "b.go"},
		},
	}

	// 1. No board override: the base applies — refused (100 > 50),
	// naming the non-test count (it differs from the cumulative...
	// here it equals it: a no-test PR keeps the pre-decision shape).
	ok, why := g.Eval(ctx, in)
	if ok || !strings.Contains(why, "diff over the line bound (100 > 50)") {
		t.Fatalf("base bound: got (%v, %q), want a line-bound refusal", ok, why)
	}

	// 2. Live write raises the board bound — the SAME evaluation
	// input now passes.
	if _, err := core.SetAutoMergeBounds(ctx, "bd", 0, 500, "setup", model.CallerOperator); err != nil {
		t.Fatalf("set bounds: %v", err)
	}
	ok, why = g.Eval(ctx, in)
	if !ok {
		t.Fatalf("board override must apply live, got: %q", why)
	}

	// 3. Live write lowers the board bound below the count — refused
	// again, with the bound naming the new value (2).
	if _, err := core.SetAutoMergeBounds(ctx, "bd", 0, 2, "setup", model.CallerOperator); err != nil {
		t.Fatalf("lower bounds: %v", err)
	}
	ok, why = g.Eval(ctx, in)
	if ok || !strings.Contains(why, "diff over the line bound (100 > 2)") {
		t.Fatalf("lowered bound: got (%v, %q), want a line-bound refusal at 2", ok, why)
	}

	// 4. The override is board-scoped: another board (no override)
	// still runs the base (50 lines) — the read errors degrade to
	// the base (never past it).
	other := &GateInput{
		Board: "none",
		Pull:  &Pull{ChangedFiles: 2, Additions: 60, Deletions: 40},
		Files: []logic.FileDelta{{Path: "a.go", Additions: 60, Deletions: 40}},
	}
	ok, why = g.Eval(ctx, other)
	if ok || !strings.Contains(why, "diff over the line bound") {
		t.Fatalf("unknown board: got (%v, %q), want the base refusal", ok, why)
	}
}
