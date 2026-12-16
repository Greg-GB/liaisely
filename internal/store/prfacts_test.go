// SPDX-License-Identifier: AGPL-3.0-only

// prfacts_test.go — ListPRArtifactRefs (M10 Phase 2,
// docs/github-integration.md §2): the board-side poller's sweep
// list — every kind="pr" artifact on every board, and nothing else.
package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

func TestListPRArtifactRefs(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "refs.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	core := logic.New(db)
	ctx := context.Background()

	for _, b := range []struct{ key, prefix string }{{"a", "A"}, {"b", "B"}} {
		if _, err := core.CreateBoard(ctx, model.BoardSpec{
			Key: b.key, Name: b.key, Prefix: b.prefix, Workflow: model.W1Default,
		}, "setup"); err != nil {
			t.Fatalf("create board %s: %v", b.key, err)
		}
	}
	// A-1: two pr artifacts; A-2: none; B-1: one. The artifact law (the
	// assignee sets them) runs through the engine, like production.
	a1, err := core.CreateTask(ctx, "a", model.TaskSpec{Title: "two PRs", Priority: 2}, "setup")
	if err != nil {
		t.Fatalf("create A-1: %v", err)
	}
	if _, err := core.MoveTask(ctx, "a", a1.Key, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("move A-1: %v", err)
	}
	if _, err := core.ClaimTask(ctx, "a", a1.Key, "a1"); err != nil {
		t.Fatalf("claim A-1: %v", err)
	}
	stA1, err := core.GetTask(ctx, "a", a1.Key, "")
	if err != nil {
		t.Fatalf("get A-1: %v", err)
	}
	if _, err := core.PatchTask(ctx, "a", a1.Key, logic.TaskPatch{
		Artifacts: &[]model.Artifact{{Kind: "pr", Ref: "7", URL: "https://github.com/acme/bbb/pull/7"}, {Kind: "pr", Ref: "8"}},
	}, &stA1.Task.Version, "a1"); err != nil {
		t.Fatalf("patch A-1: %v", err)
	}
	if _, err := core.CreateTask(ctx, "a", model.TaskSpec{Title: "no PR", Priority: 2}, "setup"); err != nil {
		t.Fatalf("create A-2: %v", err)
	}
	b1, err := core.CreateTask(ctx, "b", model.TaskSpec{Title: "one PR", Priority: 2}, "setup")
	if err != nil {
		t.Fatalf("create B-1: %v", err)
	}
	if _, err := core.MoveTask(ctx, "b", b1.Key, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("move B-1: %v", err)
	}
	if _, err := core.ClaimTask(ctx, "b", b1.Key, "a1"); err != nil {
		t.Fatalf("claim B-1: %v", err)
	}
	stB1, err := core.GetTask(ctx, "b", b1.Key, "")
	if err != nil {
		t.Fatalf("get B-1: %v", err)
	}
	if _, err := core.PatchTask(ctx, "b", b1.Key, logic.TaskPatch{
		Artifacts: &[]model.Artifact{{Kind: "pr", Ref: "9"}},
	}, &stB1.Task.Version, "a1"); err != nil {
		t.Fatalf("patch B-1: %v", err)
	}

	// Bind board a's repo (the board binding, LIA-1034); b stays
	// unbound (the configured repo answers for it).
	if err := store.WriteTx(ctx, db, func(tx *sql.Tx) error {
		return store.SetBoardGitHubRepo(ctx, tx, "a", "acme/aaa")
	}); err != nil {
		t.Fatalf("bind board a: %v", err)
	}

	refs, err := store.ListPRArtifactRefs(ctx, db)
	if err != nil {
		t.Fatalf("list refs: %v", err)
	}
	want := map[string]bool{
		"a/" + a1.Key + ":7": true,
		"a/" + a1.Key + ":8": true,
		"b/" + b1.Key + ":9": true,
	}
	if len(refs) != len(want) {
		t.Fatalf("refs = %d, want %d: %+v", len(refs), len(want), refs)
	}
	for _, r := range refs {
		k := r.Board + "/" + r.Task + ":" + r.PR
		if !want[k] {
			t.Fatalf("unexpected ref %+v (got %+v)", r, refs)
		}
		// The URL rides the sweep unit: it carries the repo identity
		// the ref is observed against (an empty URL = the
		// configured-repo default, never an error).
		if k == "a/"+a1.Key+":7" {
			if r.URL != "https://github.com/acme/bbb/pull/7" {
				t.Fatalf("ref %s: URL = %q, want the artifact's URL", k, r.URL)
			}
		} else if r.URL != "" {
			t.Fatalf("ref %s: URL = %q, want empty (no URL = the configured-repo default)", k, r.URL)
		}
		// The board binding rides the same read (LIA-1034): the bound
		// board carries its repo, the unbound board stays empty (the
		// configured repo answers for it).
		wantRepo := ""
		if r.Board == "a" {
			wantRepo = "acme/aaa"
		}
		if r.BoardRepo != wantRepo {
			t.Fatalf("ref %s: BoardRepo = %q, want %q", k, r.BoardRepo, wantRepo)
		}
	}
}
