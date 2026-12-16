// SPDX-License-Identifier: AGPL-3.0-only

// link.go — the auto-link of open PRs to board rows (LIA-235,
// docs/github-integration.md §2).
//
// The kind="pr" artifact on the row is the precondition of the whole
// PR observation chain: without it the poller never lists the PR
// (the sweep reads the artifact refs), so the row gets no PR fact,
// no auto-merge evaluation, no merged wake — the PR sits unpaired
// until someone patches the artifact by hand (the gap observed live:
// the artifact patched on at version 10 after the PR was already
// open). The citation convention already exists — every Liaisely PR
// body cites its task's LIA key — and the sweep now reads it: one list
// GET per sweep (ListOpenPulls), the citation extraction from each open
// PR body, and the engine's create-only upsert
// (Core.UpsertPRArtifact): a row that already carries a kind="pr"
// artifact — the same ref or another — is left exactly as it is.
// Idempotent across sweeps.
//
// The citation is the Task: line (M13, LIA-551, the incident of PR
// #352 binding to the row its body only mentioned in passing): a PR
// is filed for one task, and the convention's citation is the task
// line the body carries — a passing mention of another row is
// context, not a citation. And a terminal row never binds (any end
// role): a row that is done or cancelled will never use the artifact
// for the merge-wait, the wake, or the gate, so binding one is a
// wrong record, not a record at all — the refusal is logged.
package ghpoll

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// maxLinkKeysPerBody bounds the LIA keys one PR body may carry in the
// fallback path (no Task: line): the first distinct key stands in as
// the citation (M13, LIA-551). A body past the bound is anomalous —
// the sweep links the first one, deterministically.
const maxLinkKeysPerBody = 10

// liaKeyRe is the task-key citation: the LIA convention is uppercase
// (the board keys as the rows hold them). Case-sensitive on purpose —
// the row lookup is case-sensitive too, so a lowercased citation
// matches nothing (a miss, not a wrong link).
var liaKeyRe = regexp.MustCompile(`\b(LIA-[0-9]+)\b`)

// taskLineRe is the convention's citation line (M13, LIA-551,
// AGENTS.md "PR artifact references"): the PR body cites the task's
// LIA key on its Task: line — the row the PR was filed for.
// Case-insensitive on the label ("Task:"/"task:"), case-sensitive on
// the key (the row lookup law above: a lowercased key matches
// nothing, a miss, not a wrong link).
var taskLineRe = regexp.MustCompile(`(?m)^[ \t]*[Tt]ask:[ \t]*(LIA-[0-9]+)\b`)

// liaKeys extracts the distinct task keys in one PR body, in order of
// appearance, bounded at maxLinkKeysPerBody.
func liaKeys(body string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range liaKeyRe.FindAllStringSubmatch(body, -1) {
		k := m[1]
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
		if len(out) == maxLinkKeysPerBody {
			break
		}
	}
	return out
}

// linkKeyFor is the citation law (M13, LIA-551): a PR is filed for
// one task, and the body's Task: line is the citation — only it
// binds. A passing mention of another row elsewhere in the body is
// context, not a citation (the incident, 2026-11-25: PR #352's body
// cited its row on the first line and mentioned a closed row in
// passing; the every-mention sweep bound the PR to both, and the
// closed row's merge-wait ran against the wrong fact). A body without
// the convention line falls back to its FIRST distinct key — the
// pre-LIA-551 shape narrowed from every mention to the first, the
// filed-for key a conventional body puts there. Empty when the body
// carries no LIA key at all.
func linkKeyFor(body string) string {
	if m := taskLineRe.FindStringSubmatch(body); m != nil {
		return m[1]
	}
	if keys := liaKeys(body); len(keys) > 0 {
		return keys[0]
	}
	return ""
}

// endRoleStatuses is the board workflow's end-role status keys
// (M13, LIA-551): the rows the auto-link must never bind — a row in
// an end role will never use a PR artifact (the merge-wait, the wake
// and the gate read it off an active row), so a citation of one is a
// refusal, not a record.
func endRoleStatuses(workflowJSON string) ([]string, error) {
	var wf model.Workflow
	if err := json.Unmarshal([]byte(workflowJSON), &wf); err != nil {
		return nil, err
	}
	var out []string
	for _, s := range wf.Statuses {
		if s.Role == model.RoleEnd {
			out = append(out, s.Key)
		}
	}
	return out, nil
}

// linkSweep is the slow tick's auto-link pass (LIA-235): list the open
// PRs of every repo the boards observe, match each body's LIA key
// citation against the board rows, and create the missing kind="pr"
// artifact. It runs BEFORE the artifact sweep on the same tick, so a
// freshly linked row gets its first state check immediately (the
// sweep's list now includes the new ref). A failure here is logged and
// never steers the poller's interval — the check path owns the backoff.
//
// The discovery law (LIA-1034): each board's rows are discovered from
// the board's EFFECTIVE repo — its github_repo binding when set, else
// the configured repo — and a PR found in repo R binds only rows on
// boards whose effective repo is R. Boards sharing a repo share one
// list GET (one per distinct repo, one budget unit each); a repo's
// failure warns and stands down that repo, never the others.
func (p *Poller) linkSweep(ctx context.Context) {
	boards, err := store.ListBoards(ctx, p.db)
	if err != nil {
		p.log.Warn("github poller: link sweep boards", "err", err)
		return
	}
	// The effective-repo grouping: board order decides the repo order
	// (deterministic passes), boards sharing a repo share its list.
	repoBoards := make(map[string][]*store.BoardRow, len(boards))
	var repos []string
	for _, b := range boards {
		repo := p.repo
		if b.GitHubRepo != "" {
			repo = b.GitHubRepo
		}
		if _, seen := repoBoards[repo]; !seen {
			repos = append(repos, repo)
		}
		repoBoards[repo] = append(repoBoards[repo], b)
	}
	// The terminal-row law's lookup (M13, LIA-551): each board's
	// end-role statuses, read once per pass. A board whose workflow
	// does not parse is skipped fail-closed — a link onto an unknown
	// workflow would be a guess, and the sweep's idempotency makes
	// the next pass the retry.
	ends := make(map[string]map[string]bool, len(boards))
	for _, b := range boards {
		keys, err := endRoleStatuses(b.WorkflowJSON)
		if err != nil {
			p.log.Warn("github poller: link sweep workflow", "board", b.Key, "err", err)
			continue
		}
		m := make(map[string]bool, len(keys))
		for _, k := range keys {
			m[k] = true
		}
		ends[b.Key] = m
	}
	for _, repo := range repos {
		if ctx.Err() != nil {
			return
		}
		if !p.mayRead() {
			return // the budget ran out mid-pass: the next pass retries
		}
		pulls, _, err := p.client.ListOpenPulls(ctx, repo)
		if err != nil {
			// One repo's failure stands that repo down for this pass
			// (the log line is its trace); the other repos still run —
			// a board's unreachable repo never silences its neighbours.
			p.log.Warn("github poller: link sweep", "repo", repo, "err", err)
			continue
		}
		for _, pr := range pulls {
			if ctx.Err() != nil {
				return
			}
			if key := linkKeyFor(pr.Body); key != "" {
				p.linkKeys(ctx, repoBoards[repo], ends, pr.Number, key)
			}
		}
	}
}

// linkKeys resolves the cited key to a row among the boards that share
// the PR's discovery repo (keys are unique per board; a key present on
// several of THESE boards links each row — every one of them declares
// the same PR in the same repo) and upserts the artifact through the
// engine. Boards bound to other repos are not in this list at all
// (LIA-1034): a citation found in repo R must never plant an artifact
// on a board whose effective repo is not R — that artifact would
// observe the wrong repo's PR of the same number. A terminal row is
// refused (M13, LIA-551): the refusal is the sweep's visible trace of
// the terminal-row law — a warning log line naming the board, the row
// and its status.
func (p *Poller) linkKeys(ctx context.Context, boards []*store.BoardRow, ends map[string]map[string]bool, prNumber int, key string) {
	ref := strconv.Itoa(prNumber)
	for _, b := range boards {
		if ctx.Err() != nil {
			return
		}
		t, err := store.GetTaskByBoardKey(ctx, p.db, b.Key, key)
		if err != nil {
			p.log.Warn("github poller: link task lookup", "board", b.Key, "task", key, "err", err)
			continue
		}
		if t == nil {
			continue // a citation no row carries: nothing to link
		}
		if ends[b.Key][t.Status] {
			p.log.Warn("github poller: auto-link refused", "board", b.Key,
				"task", key, "pr", ref, "status", t.Status,
				"reason", "terminal row: an end-role row never uses a PR artifact")
			continue
		}
		if _, err := p.core.UpsertPRArtifact(ctx, b.Key, key, ref); err != nil {
			// The common cases: the row already carried its
			// artifact (the engine no-ops, no error) — or the row
			// raced away between the lookup and the write (a
			// refusal here, retried next sweep: idempotency makes
			// the retry safe).
			p.log.Warn("github poller: auto-link", "board", b.Key, "task", key, "pr", ref, "err", err)
		}
	}
}
