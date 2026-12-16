// SPDX-License-Identifier: AGPL-3.0-only

// github_repo.go — the board's GitHub repo binding (LIA-1034): the repo
// the board's URL-less PR artifacts are observed (and auto-merged)
// against. The binding sits between the artifact's URL (the
// per-artifact identity, which outranks everything) and the deployment's
// LIAISELY_GITHUB_REPO (the baseline for boards that bind nothing): a
// multi-board server whose boards map to different repos reads each
// board's own repo instead of every board colliding against one.
//
// The credential stays deployment-wide — the board names the repo, not
// a secret. The credential's reach is the boundary: a board naming a
// repo the token cannot see classes not-found/unauthorized loudly on
// the row (the error class), never a silent wrong-repo observation.
package logic

import (
	"context"
	"database/sql"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// validGitHubRepo reports whether repo is a bare owner/repo in GitHub's
// vocabulary: exactly one slash, two non-empty segments, each drawn from
// the allowed name characters (letters, digits, hyphen, underscore,
// dot). A URL is not a binding — the artifact's url field is the URL's
// home; this is the repo identity alone.
func validGitHubRepo(repo string) bool {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		for _, r := range p {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			case r == '-', r == '_', r == '.':
			default:
				return false
			}
		}
	}
	return true
}

// SetGitHubRepo replaces the board's GitHub repo binding (operator-class
// only, the same class law as the stale window and the automerge
// bounds): the agent class is refused with FORBIDDEN before any write,
// and no event is written; the refusal leaves no trace but itself. An
// operator-class write is live: the next poller sweep's ref read joins
// the board row and observes against the new repo, no restart.
//
// "" clears the binding back to the deployment's configured repo (the
// single-repo default); a non-empty value must be a bare owner/repo —
// anything else is a client error (the engine never stores a value the
// resolution cannot use).
func (c *Core) SetGitHubRepo(ctx context.Context, board, repo, actor string, caller model.CallerClass) (*model.Board, error) {
	if repo != "" && !validGitHubRepo(repo) {
		return nil, model.BadRequest("github_repo must be owner/repo (e.g. acme/widgets) or \"\" to clear the binding — a URL belongs on the artifact, not here")
	}
	if caller == model.CallerAgent {
		return nil, model.New(model.CodeForbidden, "the board's GitHub repo binding is operator-only (it repoints what the deployment observes — set it from the operator surface, e.g. the local CLI)")
	}
	now := c.clock.Now()
	var seqs []int64
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		if _, _, err := c.boardAndWorkflow(ctx, tx, board); err != nil {
			return err
		}
		if err := c.touchAgentTx(ctx, tx, board, actor, now); err != nil {
			return err
		}
		if err := store.SetBoardGitHubRepo(ctx, tx, board, repo); err != nil {
			return model.Internalf("set board github repo: %v", err)
		}
		s, err := store.AppendEvent(ctx, tx, board, nil, string(model.EventGitHubRepoSet), actor,
			dataJSON(map[string]any{"field": "github_repo", "repo": repo}), now)
		if err != nil {
			return err
		}
		seqs = append(seqs, s)
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	if c.obs != nil {
		c.obs.OnEvent(string(model.EventGitHubRepoSet))
	}
	return c.GetBoard(ctx, board)
}
