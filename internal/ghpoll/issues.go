// SPDX-License-Identifier: AGPL-3.0-only

// issues.go — the issue bridge's sweep (M14, LIA-454,
// docs/github-integration.md §10): the slow tick's third pass.
// One list GET (the repo's open issues) plus one GET per tracked ref.
// The client methods classify exactly as GetPull's do (a class, never
// the message); the engine owns the seed and observation law — the sweep
// only carries GitHub's answer across the process boundary.
package ghpoll

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// maxIssuesPerList bounds one list GET (one page): a board's repo has
// dozens of open issues, not thousands.
// ponytail: one page — a repo past 100 open issues loses the excess
// until they drop below the bound; a paginated walk is the upgrade.
const maxIssuesPerList = 100

// Issue is the slice of a GitHub issue the bridge reads (§10): the
// number (the join), the title, the body, the HTML URL (the
// click-back), the state, the labels (the zero-config mapping), the
// closed instant (the closed evidence) — and, on the list endpoint
// only, the pull marker (the issues endpoint lists PRs too; the bridge
// excludes them, §10.7).
type Issue struct {
	Number   int
	Title    string
	Body     string
	URL      string
	State    string // "open" | "closed"
	Labels   []string
	ClosedAt *time.Time
	IsPR     bool
}

// issueBody is the endpoint's wire shape (the Pull/pullBody pattern).
type issueBody struct {
	Number   int     `json:"number"`
	Title    string  `json:"title"`
	Body     string  `json:"body"`
	HTMLURL  string  `json:"html_url"`
	State    string  `json:"state"`
	ClosedAt *string `json:"closed_at"`
	Labels   []struct {
		Name string `json:"name"`
	} `json:"labels"`
	PullRequest *struct{} `json:"pull_request"`
}

func (b issueBody) toIssue() Issue {
	var closedAt *time.Time
	if b.ClosedAt != nil {
		if t, err := time.Parse(time.RFC3339, *b.ClosedAt); err == nil {
			closedAt = &t
		}
	}
	labels := make([]string, 0, len(b.Labels))
	for _, l := range b.Labels {
		labels = append(labels, l.Name)
	}
	return Issue{
		Number: b.Number, Title: b.Title, Body: b.Body, URL: b.HTMLURL,
		State: b.State, Labels: labels, ClosedAt: closedAt,
		IsPR: b.PullRequest != nil,
	}
}

// issueQuery is the shared issue GET: the classification is
// GetPull's — a class, never the message.
func (c *Client) issueQuery(ctx context.Context, path string) ([]byte, http.Header, Rate, *PollError) {
	tok, err := c.authorize(ctx)
	if err != nil {
		return nil, nil, Rate{}, err.(*PollError)
	}
	url := c.BaseURL + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, nil, Rate{}, &PollError{Class: model.PRErrorUnreachable}
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("User-Agent", c.UserAgent)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, nil, Rate{}, &PollError{Class: model.PRErrorUnreachable}
	}
	defer resp.Body.Close()
	rate := parseRate(resp.Header)
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, nil, rate, &PollError{Class: model.PRErrorUnreachable}
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return body, resp.Header, rate, nil
	case http.StatusUnauthorized:
		return nil, nil, rate, &PollError{Class: model.PRErrorUnauthorized}
	case http.StatusForbidden, http.StatusTooManyRequests:
		if rate.Remaining == 0 || isRateLimitBody(body) {
			return nil, nil, rate, &PollError{Class: model.PRErrorRateLimited}
		}
		return nil, nil, rate, &PollError{Class: model.PRErrorUnauthorized}
	case http.StatusNotFound:
		return nil, nil, rate, &PollError{Class: model.PRErrorNotFound}
	default:
		return nil, nil, rate, &PollError{Class: model.PRErrorUnreachable}
	}
}

// ListOpenIssues reads the repo's open issues (one list GET, one page,
// §10.5). The endpoint answers issues AND pulls; the IsPR marker rides
// each entry so the caller excludes (the bridge seeds issues, not PRs,
// §10.7).
func (c *Client) ListOpenIssues(ctx context.Context, repo string) ([]Issue, Rate, error) {
	body, _, rate, pe := c.issueQuery(ctx,
		"/repos/"+repo+"/issues?state=open&per_page="+strconv.Itoa(maxIssuesPerList))
	if pe != nil {
		return nil, rate, pe
	}
	var raw []issueBody
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, rate, &PollError{Class: model.PRErrorUnreachable}
	}
	out := make([]Issue, 0, len(raw))
	for _, b := range raw {
		out = append(out, b.toIssue())
	}
	return out, rate, nil
}

// GetIssue reads one issue by number (the tracked-ref observation,
// §10.5): the state plus, when closed, the closed instant.
func (c *Client) GetIssue(ctx context.Context, repo string, n int) (*Issue, Rate, error) {
	body, _, rate, pe := c.issueQuery(ctx, "/repos/"+repo+"/issues/"+strconv.Itoa(n))
	if pe != nil {
		pe.PR = n // the ref stamp (the GetPull convention)
		return nil, rate, pe
	}
	var raw issueBody
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, rate, &PollError{Class: model.PRErrorUnreachable, PR: n}
	}
	is := raw.toIssue()
	return &is, rate, nil
}

// issueTargetBoard resolves the bridge's target board (design §10.1):
// the operator's explicit board when set, else the sole board (the
// single-board deployment, the normal case). Zero boards or several
// with no explicit: a named refusal, logged ONCE (a fresh operator
// creating the board later finds the bridge live on the next sweep —
// the refusal is a log line, not a restart). ok = whether a target
// exists this tick. The row rides back for the board's EFFECTIVE repo
// (LIA-1034): the bridge lists and observes the target board's repo —
// its github_repo binding when set, else the configured one.
func (p *Poller) issueTargetBoard(ctx context.Context) (*store.BoardRow, bool) {
	if p.issuesBoard != "" {
		b, err := store.GetBoard(ctx, p.db, p.issuesBoard)
		if err != nil || b == nil {
			if !p.issueBoardWarned {
				p.issueBoardWarned = true
				p.log.Warn("issue bridge: the configured board does not exist — the bridge is off until it does", "board", p.issuesBoard)
			}
			return nil, false
		}
		return b, true
	}
	boards, err := store.ListBoards(ctx, p.db)
	if err != nil {
		p.log.Warn("issue bridge: board list", "err", err)
		return nil, false
	}
	switch len(boards) {
	case 0:
		if !p.issueBoardWarned {
			p.issueBoardWarned = true
			p.log.Warn("issue bridge: no board on this instance — the bridge is off until one exists (or LIAISELY_ISSUES_BOARD names one)")
		}
		return nil, false
	case 1:
		return boards[0], true
	default:
		if !p.issueBoardWarned {
			p.issueBoardWarned = true
			p.log.Warn("issue bridge: several boards and no LIAISELY_ISSUES_BOARD — the bridge is off until the operator names one")
		}
		return nil, false
	}
}

// issueSweep is the slow tick's third pass (design §10.5): the new
// open issues become seeds (the engine's join makes it idempotent),
// and every tracked ref gets its state observed through the poller
// fact path (a close never moves the row — the engine law). A failure
// class steers the same interval as the PR checks (the shared quota).
func (p *Poller) issueSweep(ctx context.Context) {
	if !p.issues {
		return
	}
	board, ok := p.issueTargetBoard(ctx)
	if !ok {
		return
	}
	boardKey := board.Key
	// The bridge's repo law (LIA-1034): the target board's EFFECTIVE
	// repo — its github_repo binding when set, else the configured one.
	// The bridge seeds and observes ONE board, so one repo serves the
	// whole sweep.
	repo := p.repo
	if board.GitHubRepo != "" {
		repo = board.GitHubRepo
	}
	open, rate, err := p.client.ListOpenIssues(ctx, repo)
	if err != nil {
		class := model.PRErrorUnreachable
		if pe := IsPollError(err); pe != nil {
			class = pe.Class
		}
		p.log.Warn("github poller: issue list", "class", class)
		p.onFailure(class, rate)
		return
	}
	p.onSuccess(rate)

	tracked, err := store.ListIssueArtifactRefs(ctx, p.db)
	if err != nil {
		p.log.Warn("github poller: issue refs", "err", err)
		return
	}
	trackedOnBoard := make(map[string]bool, len(tracked))
	for _, r := range tracked {
		if r.Board == boardKey {
			trackedOnBoard[r.Issue] = true
		}
	}

	// The seed pass: every open issue the board does not carry. The
	// PR marker excludes (a PR is not an issue, §10.7).
	for _, is := range open {
		if ctx.Err() != nil {
			return
		}
		if is.IsPR {
			continue
		}
		ref := strconv.Itoa(is.Number)
		if trackedOnBoard[ref] {
			continue
		}
		seed := model.IssueSeed{
			Number: is.Number, Title: is.Title, Body: is.Body,
			URL: is.URL, Labels: is.Labels,
		}
		if _, _, err := p.core.SyncIssueTask(ctx, boardKey, seed, model.PollerActor); err != nil {
			// The common case: the title hit a cap or the board
			// raced away. The refusal is named; the next sweep
			// retries (idempotency makes it safe).
			p.log.Warn("issue bridge: seed", "issue", is.Number, "err", err)
		}
	}

	// The observation pass: every tracked ref, one GET each. A
	// closed issue without the closed instant is a GitHub anomaly —
	// nothing is reported (the engine refuses the evidence-less
	// closed observation; guessing an instant is exactly what it
	// must not do).
	for _, r := range tracked {
		if r.Board != boardKey {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		n, err := strconv.Atoi(r.Issue)
		if err != nil {
			continue // a non-numeric ref is a data anomaly (the write law forbids it)
		}
		is, rate2, err := p.client.GetIssue(ctx, repo, n)
		if err != nil {
			class := model.PRErrorUnreachable
			if pe := IsPollError(err); pe != nil {
				class = pe.Class
			}
			p.log.Warn("issue bridge: issue read", "issue", r.Issue, "class", class)
			p.onFailure(class, rate2)
			continue
		}
		p.onSuccess(rate2)
		rep := model.IssueFactReport{Issue: r.Issue}
		switch is.State {
		case "open":
			rep.State = model.IssueStateOpen
		case "closed":
			if is.ClosedAt == nil {
				p.log.Warn("issue bridge: closed without the closed instant", "issue", r.Issue)
				continue
			}
			rep.State = model.IssueStateClosed
			rep.ClosedAt = is.ClosedAt
		default:
			continue // a state GitHub does not name: no observation
		}
		if _, err := p.core.ReportPollerIssueFact(ctx, r.Board, r.Task, rep); err != nil {
			// The board side refused (the row raced away). No
			// backoff: GitHub answered.
			p.log.Warn("issue bridge: report", "issue", r.Issue, "err", err)
		}
	}
}
