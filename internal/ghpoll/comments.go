// SPDX-License-Identifier: AGPL-3.0-only

// comments.go — the PR comment surfacing's sweep (LIA-469,
// docs/github-integration.md): the slow tick's fourth pass. The new
// comments on every PR-carrying row's PR land in the task thread as
// poller-authored comments — the engine owns the cursor law (what is
// new, what gets written); this sweep just carries GitHub's answer
// across the process boundary (the issue-bridge premise).
package ghpoll

import (
	"context"
	"strconv"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// commentSweep is the slow tick's fourth pass (LIA-469): for every
// PR-carrying row, both comment endpoints of the row's PR, and the
// observations reported to the engine's cursor law. A re-sweep with no
// new comments writes nothing (the engine's idempotency). A failed GET
// classifies, logs, and skips that endpoint for this sweep (the cursor
// is untouched — the next sweep retries; law §1.9: a comment-endpoint
// failure never touches pr_facts).
func (p *Poller) commentSweep(ctx context.Context) {
	if !p.comments {
		return
	}
	refs, err := store.ListPRArtifactRefs(ctx, p.db)
	if err != nil {
		p.log.Warn("github poller: comment sweep list", "err", err)
		return
	}
	term := p.terminalSet(ctx) // M13, LIA-540: terminal refs are never re-read
	for _, r := range refs {
		if ctx.Err() != nil {
			return
		}
		if term[idOf(r)] {
			continue
		}
		n, err := strconv.Atoi(r.PR)
		if err != nil {
			continue // a non-numeric ref is a data anomaly (the write law forbids it)
		}
		// The same repo resolution as the check path (URL > board
		// binding > configured): a cross-repo artifact's comments
		// live in the URL's repo, never the wrong one.
		repo, foreign := resolveRepo(p.repo, r, p.log)
		if foreign {
			continue // the collision law: the comment endpoints are per-forge too
		}
		for _, endpoint := range []string{"issue", "review"} {
			if ctx.Err() != nil {
				return
			}
			if !p.mayRead() {
				return // the read budget ran out: the rest rolls to the next tick
			}
			comments, rate, err := p.client.ListPRComments(ctx, repo, n, endpoint)
			if err != nil {
				class := model.PRErrorUnreachable
				if pe := IsPollError(err); pe != nil {
					class = pe.Class
				}
				p.log.Warn("github poller: comment read", "pr", r.PR, "endpoint", endpoint, "class", class)
				p.onFailure(class, rate)
				continue
			}
			p.onSuccess(rate)
			obs := make([]model.PRCommentObs, 0, len(comments))
			for _, cm := range comments {
				obs = append(obs, model.PRCommentObs{
					Endpoint: endpoint, ID: cm.ID, Author: cm.Author,
					Body: cm.Body, URL: cm.URL, At: cm.Created,
				})
			}
			if _, err := p.core.ReportPollerPRComments(ctx, r.Board, r.Task, r.PR, obs); err != nil {
				// The common case: the row went away between the
				// list and the report. The refusal is named; the
				// next sweep retries (the cursor law makes it safe).
				p.log.Warn("github poller: comment report", "pr", r.PR, "endpoint", endpoint, "err", err)
			}
		}
	}
}
