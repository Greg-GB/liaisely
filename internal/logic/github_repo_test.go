// SPDX-License-Identifier: AGPL-3.0-only

// github_repo_test.go — the board's GitHub repo binding (LIA-1034):
// the operator-class law (the agent class is refused before any write),
// the owner/repo validation (a URL, a single segment, or a foreign
// character is a client error — the engine never stores a value the
// resolution cannot use), the live write (the board read carries the
// binding; "" clears it back to unset), and the audit event.
package logic

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

func TestSetGitHubRepo(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ctx := e.ctx()

	// The agent class is refused before any write.
	_, err := e.core.SetGitHubRepo(ctx, e.board, "acme/widgets", "worker", model.CallerAgent)
	if err == nil {
		t.Fatal("the agent class must be refused")
	}
	ce, ok := model.As(err)
	if !ok || ce.Code != model.CodeForbidden {
		t.Fatalf("want FORBIDDEN, got: %v", err)
	}
	b, err := e.core.GetBoard(ctx, e.board)
	if err != nil {
		t.Fatalf("get board: %v", err)
	}
	if b.GitHubRepo != "" {
		t.Fatalf("the refused write left a binding: %q", b.GitHubRepo)
	}

	// Malformed values are client errors — a URL belongs on the
	// artifact, not here; the resolution law takes owner/repo only.
	for _, bad := range []string{
		"https://github.com/acme/widgets",
		"widgets",
		"acme/sub/widgets",
		"ac me/widgets",
		"acme/wid gets",
		"acme/",
	} {
		if _, err := e.core.SetGitHubRepo(ctx, e.board, bad, "op", model.CallerOperator); err == nil {
			t.Fatalf("%q must be refused", bad)
		} else if ce, ok := model.As(err); !ok || ce.Code != model.CodeBadRequest {
			t.Fatalf("%q: want BAD_REQUEST, got: %v", bad, err)
		}
	}

	// The operator write is live: the board read carries the binding.
	if _, err := e.core.SetGitHubRepo(ctx, e.board, "acme/widgets", "op", model.CallerOperator); err != nil {
		t.Fatalf("operator write: %v", err)
	}
	b, err = e.core.GetBoard(ctx, e.board)
	if err != nil {
		t.Fatalf("get board: %v", err)
	}
	if b.GitHubRepo != "acme/widgets" {
		t.Fatalf("binding after write = %q, want acme/widgets", b.GitHubRepo)
	}

	// "" clears it back to unset (the configured repo answers).
	if _, err := e.core.SetGitHubRepo(ctx, e.board, "", "op", model.CallerOperator); err != nil {
		t.Fatalf("clear: %v", err)
	}
	b, err = e.core.GetBoard(ctx, e.board)
	if err != nil {
		t.Fatalf("get board: %v", err)
	}
	if b.GitHubRepo != "" {
		t.Fatalf("binding after clear = %q, want empty", b.GitHubRepo)
	}

	// The operator writes leave the board-level event in the log — the
	// refused agent write and the malformed values leave no trace but
	// themselves: exactly two events for the two writes above.
	events, err := store.ListEvents(ctx, e.core.db, e.board, 0, 100)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	n := 0
	for _, ev := range events {
		if ev.Kind == string(model.EventGitHubRepoSet) {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("github-repo-set events = %d, want 2 (the two operator writes)", n)
	}
}
