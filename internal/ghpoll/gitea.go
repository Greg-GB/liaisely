// SPDX-License-Identifier: AGPL-3.0-only

// gitea.go — the Gitea read client for foreign-forge PR refs (layer 2
// of the forge law) and the sweep's Gitea observation path (checkGitea).
// WIRED on the host->forge RESOLUTION boundary (pi's design read on the
// forge-law thread): check() observes a
// foreign ref through this client ONLY when the artifact URL's host(:port)
// names the configured Gitea endpoint (giteaObsTarget); non-matching
// foreign hosts take the layer-1 skip byte-for-byte. The client maps a
// Gitea PR's JSON onto the SAME *Pull the GitHub client produces, so the
// observation law is one law — with the fact's repo carrying the Gitea
// identity (pi's note 2) so it stays distinguishable from a same-numbered
// GitHub fact.
//
// The classification law is the GitHub client's, byte-for-byte (design
// §5): a class, never the message — 401 unauthorized, 403/429 the
// rate-limit tell, 404 not-found (mapping drift, not a storm), 5xx and
// transport unreachable. Gitea's token auth is the "token" scheme (not
// GitHub's Bearer — Gitea's own law); the URL carries the /api/v1
// prefix the instance serves.
//
// Field mapping (the Gitea 29.0.0 PR JSON shape): state ("open"/"closed"), merged (bool), merged_at,
// merge_commit_sha, head.sha, labels[].name, body, updated_at,
// changed_files, mergeable. Additions/deletions are NOT in Gitea's PR
// JSON (the files endpoint carries them — a follow-on surface, and the
// policy's bound gates are GitHub-only by construction anyway); a
// merged Gitea PR reads state="closed" + merged=true + merged_at +
// merge_commit_sha (the live shape).
package ghpoll

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// GiteaClient is a read-only Gitea REST client for one token (the
// mirrors' credential — a separate secret from the GitHub PAT; the
// config law that wires it is the zero-Config-OFF convention's, the
// LIAISELY_GITHUB_TOKEN precedent: absent config, no client, no
// outbound calls, byte-for-byte the layer-1 skip).
type GiteaClient struct {
	BaseURL   string // the instance root (http://host:3000; tests point it at a stub)
	Token     string // the Gitea token (the "token" auth scheme)
	UserAgent string
	HTTP      *http.Client
}

// giteaPullBody is the slice of Gitea's PullRequest JSON the fact path
// reads (the live-verified shape; the instance's full JSON carries far
// more — the repo object alone dwarfs this). number falls back to
// index (Gitea carries both, same value).
type giteaPullBody struct {
	Number   int        `json:"number"`
	Index    int        `json:"index"`
	State    string     `json:"state"`
	Merged   bool       `json:"merged"`
	MergedAt *time.Time `json:"merged_at"`
	MergeSHA string     `json:"merge_commit_sha"`
	Head     struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Body         string    `json:"body"`
	UpdatedAt    time.Time `json:"updated_at"`
	ChangedFiles int       `json:"changed_files"`
	Mergeable    *bool     `json:"mergeable"`
	// RequestedReviewers — the forge-side review request:
	// the PR's requested reviewers as the instance lists them (the
	// user objects carry login; live-verified on the instance
	// 2027-01-02). nil = the field was absent (not observed — the
	// engine preserves the stored anchor); present = the observed set
	// (possibly empty).
	RequestedReviewers []struct {
		Login string `json:"login"`
	} `json:"requested_reviewers"`
}

// GetPull fetches one PR's observed state from the Gitea instance —
// the GitHub client's shape-for-shape twin: the same *Pull, the same
// failure classes, the same rate law. Every failure returns a
// *PollError carrying a failure class; a 200 with an undecodable body
// classifies as unreachable (a transient shape change is not a fact
// about the PR — the next poll retries).
func (c *GiteaClient) GetPull(ctx context.Context, repo string, ref int) (*Pull, Rate, error) {
	url := strings.TrimSuffix(c.BaseURL, "/") + "/api/v1/repos/" + repo + "/pulls/" + strconv.Itoa(ref)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, Rate{}, &PollError{Class: model.PRErrorUnreachable, PR: ref}
	}
	req.Header.Set("Authorization", "token "+c.Token) // Gitea's scheme, not GitHub's Bearer
	req.Header.Set("User-Agent", c.UserAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		// A transport failure: the service is unreachable — a class,
		// never the message.
		return nil, Rate{}, &PollError{Class: model.PRErrorUnreachable, PR: ref}
	}
	defer resp.Body.Close()

	rate := parseRate(resp.Header)
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, rate, &PollError{Class: model.PRErrorUnreachable, PR: ref}
	}
	switch resp.StatusCode {
	case http.StatusOK:
		var pb giteaPullBody
		if err := json.Unmarshal(body, &pb); err != nil {
			return nil, rate, &PollError{Class: model.PRErrorUnreachable, PR: ref}
		}
		num := pb.Number
		if num == 0 {
			num = pb.Index
		}
		labels := make([]string, 0, len(pb.Labels))
		for _, l := range pb.Labels {
			labels = append(labels, l.Name)
		}
		// The reviewer set: nil in = nil out (the field
		// absent is the not-observed signal); present = the observed
		// logins (the instance's user objects carry login; empty logins
		// drop — nothing to wake).
		var reviewers []string
		if pb.RequestedReviewers != nil {
			reviewers = make([]string, 0, len(pb.RequestedReviewers))
			for _, rr := range pb.RequestedReviewers {
				if rr.Login != "" {
					reviewers = append(reviewers, rr.Login)
				}
			}
		}
		return &Pull{
			Number:             num,
			State:              pb.State,
			Merged:             pb.Merged,
			MergedAt:           pb.MergedAt,
			MergeSHA:           pb.MergeSHA,
			HeadSHA:            pb.Head.SHA,
			ChangedFiles:       pb.ChangedFiles,
			Mergeable:          pb.Mergeable,
			UpdatedAt:          pb.UpdatedAt,
			Body:               pb.Body,
			Labels:             labels,
			RequestedReviewers: reviewers,
		}, rate, nil
	case http.StatusUnauthorized:
		return nil, rate, &PollError{Class: model.PRErrorUnauthorized, PR: ref}
	case http.StatusForbidden, http.StatusTooManyRequests:
		// The GitHub client's rate-limit tell, carried over: an
		// exhausted quota (the Remaining: 0 header or a rate-limit
		// body) is rate-limited; the rest is a refused token.
		if rate.Remaining == 0 || isRateLimitBody(body) {
			return nil, rate, &PollError{Class: model.PRErrorRateLimited, PR: ref}
		}
		return nil, rate, &PollError{Class: model.PRErrorUnauthorized, PR: ref}
	case http.StatusNotFound:
		// The PR (or the repo) does not exist on the instance: a
		// mapping-drift fact, not a query failure worth a storm.
		return nil, rate, &PollError{Class: model.PRErrorNotFound, PR: ref}
	default:
		// 5xx and the rest: not a fact about the PR — unreachable.
		return nil, rate, &PollError{Class: model.PRErrorUnreachable, PR: ref}
	}
}

// checkGitea is one Gitea observation: check()'s fact path for a
// foreign-forge ref on the CONFIGURED forge (layer 2 of the forge law
// — the host->forge resolution boundary, pi's design read on the
// forge-law thread). The same observation law as check(): one GET, one engine
// report, the merged-evidence requirement, the label faces on an open
// PR — with two differences the boundary carries:
//
//   - The fact's repo is the Gitea repo (pi's note 2): the forge is
//     explicit on the fact, so it stays distinguishable from a
//     same-numbered GitHub fact. The GitHub path leaves the field empty
//     (the single-forge construction, byte-for-byte).
//   - A Gitea failure steers NOTHING: the interval is the GitHub sweep's
//     backoff state (design §5) — a Gitea outage must not slow GitHub
//     polling. The ERROR observation lands on the row (the same class
//     law: a class, never the message) and that is all. The liveness
//     stamp (lastSuccess) likewise stays the GitHub poller's.
//
// The merge act never rides this path: Policy.consider() skips every
// foreign ref (the layer-1 law) — the merge act is GitHub-only by
// construction. The check-run and diff halves stay unobserved here
// (Gitea's commit-statuses and files surfaces are follow-ons; the PR
// JSON carries neither the check runs nor the diff size the halves
// need) — a state/error observation only.
func (p *Poller) checkGitea(ctx context.Context, r store.PRArtifactRef, repo string, ref int) {
	pr, _, err := p.gitea.GetPull(ctx, repo, ref)
	if err != nil {
		pe := IsPollError(err)
		class := model.PRErrorUnreachable
		if pe != nil {
			class = pe.Class
		}
		if _, rerr := p.core.ReportPollerPRFact(ctx, r.Board, r.Task,
			model.PRFactReport{PR: r.PR, ErrorClass: class}); rerr != nil {
			p.log.Warn("gitea observation: error report", "board", r.Board, "task", r.Task, "pr", r.PR, "class", class, "err", rerr)
		}
		// Named, never silent — and no interval steer (the law above).
		p.log.Warn("gitea observation: query failed", "board", r.Board, "task", r.Task, "pr", r.PR, "repo", repo, "class", class)
		return
	}
	rep := model.PRFactReport{PR: r.PR, Repo: repo}
	switch {
	case pr.Merged:
		if pr.MergedAt == nil || pr.MergeSHA == "" {
			// The merged-evidence law (check()'s, mirrored): a merged
			// PR without the evidence reports nothing — the engine
			// refuses a merged observation without it, and guessing
			// the evidence is exactly what the engine must not do.
			p.log.Warn("gitea observation: merged without evidence", "board", r.Board, "task", r.Task, "pr", r.PR)
			return
		}
		rep.State = model.PRStateMerged
		rep.MergedAt = pr.MergedAt
		rep.MergeCommit = pr.MergeSHA
	case pr.State == "open":
		rep.State = model.PRStateOpen
		// The late-hold faces (M14), mirrored from check():
		// the label's appearance on both faces as THIS sweep sees it.
		rep.NoAutoPRLabel = hasLabel(pr.Labels, p.noAutoLabel)
		// The forge-side review request: the requested
		// reviewers as THIS sweep sees them — the engine diffs the set
		// against the stored anchor and wakes each newly added
		// registered board agent once.
		rep.RequestedReviewers = pr.RequestedReviewers
		if t, terr := store.GetTaskByBoardKey(ctx, p.db, r.Board, r.Task); terr != nil {
			p.log.Warn("gitea observation: row label read", "board", r.Board, "task", r.Task, "err", terr)
		} else if t != nil {
			rep.NoAutoRowLabel = hasLabel(t.Labels, p.noAutoLabel)
		}
	default:
		rep.State = model.PRStateClosed
	}
	if _, err := p.core.ReportPollerPRFact(ctx, r.Board, r.Task, rep); err != nil {
		// The forge answered; the board side refused (the task raced
		// away between the sweep list and the report). No backoff, no
		// steer — the interval is the GitHub sweep's.
		p.log.Warn("gitea observation: report", "board", r.Board, "task", r.Task, "pr", r.PR, "err", err)
		return
	}
}
