// SPDX-License-Identifier: AGPL-3.0-only

// client.go — the poller's GitHub client (M10 Phase 2,
// docs/github-integration.md §2/§4): hand-rolled stdlib
// net/http + encoding/json (the otlp pusher precedent), pull-only —
// one GET per PR, no webhook, no push of any kind (§6).
//
// The client reads exactly what the design allows: the PR state the
// fact law carries (§6: {open, merged, closed} + merged_at +
// merge_commit) plus the gate fields the auto-merge policy needs (§9:
// head SHA, diff size, mergeability) and one commit's check runs (§9:
// the policy's CI gates) — nothing else. Every failure maps to one of
// the four failure classes (design §5): a class, never the message — a
// message carries the URL and the token shape, and neither may reach a
// log line or the fact row.
//
// This client is READ-ONLY by construction: it has no write methods.
// The one board-side GitHub write (the policy's merge act, §9) goes
// through the separate Merger — which may hold the same token value
// (single-credential mode, LIA-208), but the write capability is the
// Merger's alone: the read client has no write methods and no path to
// gain them, structurally.
package ghpoll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
)

// DefaultBaseURL is the GitHub REST base; the struct field exists so
// tests point the client at a stub (like otlp's Endpoint).
const DefaultBaseURL = "https://api.github.com"

// filesPerPage is the files endpoint's page size for the sweep's ONE
// paid files read. The diff-bound gate's file bound (the documented
// default: 20 files) is BELOW it, so a page-complete list always
// suffices for the gate; a PR over the file bound is refused by the
// free gate before the read. A page that comes back FULL is the
// truncation signal: the caller degrades to the cumulative count
// (fail-closed) instead of trusting a partial list.
const filesPerPage = 30

// Client is a read-only GitHub REST client for one token.
type Client struct {
	BaseURL string // https://api.github.com (test hook)
	Token   string // the operator's fine-grained PAT (read-only scopes, §4)
	// TokenFunc, when non-nil, is consulted for a fresh bearer on every
	// request — the app credential mode (LIA-168): the static Token is
	// then ignored (the installation token self-refreshes; the PAT is
	// a creation-time value).
	TokenFunc func(ctx context.Context) (string, error)
	UserAgent string // GitHub requires a User-Agent on every request
	HTTP      *http.Client
}

// authorize returns the bearer for one request: TokenFunc (the app
// credential mode) when set, else the static Token. A mint failure
// classifies by the poller's failure law: an unreachable mint
// (transport/5xx) is PRErrorUnreachable (the next poll retries), a
// refused mint (a bad key/ID/permission) is PRErrorUnauthorized (a
// fix, not a retry). A class, never the message.
func (c *Client) authorize(ctx context.Context) (string, error) {
	if c.TokenFunc == nil {
		return c.Token, nil
	}
	tok, err := c.TokenFunc(ctx)
	if err == nil {
		return tok, nil
	}
	var me *MintError
	if errors.As(err, &me) {
		if me.Unreachable {
			return "", &PollError{Class: model.PRErrorUnreachable}
		}
		return "", &PollError{Class: model.PRErrorUnauthorized}
	}
	return "", &PollError{Class: model.PRErrorUnauthorized}
}

// NewClient builds a Client with sane defaults (10s timeout — a poll is
// one small GET; the backoff, not a long retry, is the recovery path). The
// repo is per-call (GetPull): the client is token-scoped, repo-agnostic.
func NewClient(token string) *Client {
	return &Client{
		BaseURL:   DefaultBaseURL,
		Token:     token,
		UserAgent: "liaisely-board-poller",
		HTTP:      &http.Client{Timeout: 10 * time.Second},
	}
}

// Pull is the slice of a GitHub pull request the poller reads: the
// state triple + the merged evidence (design §6), plus the fields the
// auto-merge policy's gates need (M11, LIA-130, autonomy §5): the head
// SHA (the check runs are read against it), the diff size (the bound
// gate), and the mergeability flag (the conflict gate). Still ONE GET —
// the same endpoint, the same read-only permission.
type Pull struct {
	Number   int
	State    string // GitHub's state: "open" or "closed" (a merged PR is closed)
	Merged   bool
	MergedAt *time.Time
	MergeSHA string // merge_commit_id

	// HeadSHA is the PR's current head commit (the check runs the
	// policy evaluates run against it — a new push moves it, and the
	// old head's green runs are not the current head's).
	HeadSHA string
	// ChangedFiles / Additions / Deletions are the PR's cumulative diff
	// size (the policy's bound gate).
	ChangedFiles int
	Additions    int
	Deletions    int
	// Mergeable is GitHub's mergeability (nil while GitHub computes it,
	// false when the branch conflicts): the policy's conflict gate.
	Mergeable *bool
	// UpdatedAt is the PR's GitHub updated_at — the verdict-staleness
	// law's signal (M13, LIA-492): a push to the head moves it, and so
	// do a comment or a label change (an over-refusal in the safe
	// direction: the merge is held until a re-verdict, which converges).
	UpdatedAt time.Time
	// Body is the PR's description text (the auto-link's citation
	// source, LIA-235): the convention every Liaisely PR body cites
	// its task's LIA key, and the poller matches that citation
	// against the board rows.
	Body string
	// Labels are the PR's GitHub label names (the no-auto gate's PR
	// face, LIA-506): the owner's hold label applied at PR creation
	// rides the PR — the gate reads it here, and the row's labels
	// too. Same per-sweep GET — no new read.
	Labels []string
	// RequestedReviewers is the set of reviewers the PR shows as
	// requested (the forge-side review request: the forge
	// logins as the forge lists them. nil = the field was absent from
	// the response (not observed — the engine preserves the stored
	// set); an empty non-nil set = observed with no reviewers
	// requested. Same per-sweep GET — no new read.
	RequestedReviewers []string
}

// Rate is the slice of the X-RateLimit-* headers the poller acts on
// (design §2: back off when the core quota runs low). Remaining < 0 is
// "unknown" (the header was absent). Reset / SecondaryReset are the
// X-RateLimit-Reset and X-RateLimit-Reset-Secondary instants (unix
// seconds in the headers); zero = absent (M13, LIA-540: a rate-limited
// response's reset turns the backoff into the actual reset).
type Rate struct {
	Remaining      int
	Reset          time.Time
	SecondaryReset time.Time
}

// PollError is a failed PR query, classified: Err() is safe to log
// (the class and the PR number, never a URL or a token shape).
type PollError struct {
	Class string // model.PRError* — one of the four failure classes
	PR    int    // the PR number queried (0 when the query never left)
}

// Error implements error.
func (e *PollError) Error() string {
	if e.PR == 0 {
		return "github poll: " + e.Class
	}
	return fmt.Sprintf("github poll: PR %d: %s", e.PR, e.Class)
}

// pullBody is the JSON shape GET /repos/{repo}/pulls/{n} answers, read
// as far as the design allows (§6 + §9: the state fields plus the
// policy's gate fields).
type pullBody struct {
	Number      int        `json:"number"`
	State       string     `json:"state"`
	Merged      bool       `json:"merged"`
	MergedAt    *time.Time `json:"merged_at"`
	MergeCommit string     `json:"merge_commit_sha"`
	MergeSHA    string     `json:"merge_commit_id"`
	Head        struct {
		SHA string `json:"sha"`
	} `json:"head"`
	ChangedFiles int       `json:"changed_files"`
	Additions    int       `json:"additions"`
	Deletions    int       `json:"deletions"`
	Mergeable    *bool     `json:"mergeable"`
	UpdatedAt    time.Time `json:"updated_at"`
	Body         string    `json:"body"`
	Labels       []struct {
		Name string `json:"name"`
	} `json:"labels"`
	RequestedReviewers []struct {
		Login string `json:"login"`
	} `json:"requested_reviewers"`
}

// CheckRun is one check run of a commit's status (design §9): the slice
// the auto-merge policy acts on — the job name (the workflow job is the
// check run) plus the terminal state.
type CheckRun struct {
	Name       string // the check run's name (the workflow job name)
	Status     string // "queued" | "in_progress" | "completed"
	Conclusion string // set when completed: "success" | "failure" | "neutral" | ...
}

// GetPull fetches one PR's observed state plus the rate-limit header.
// Every failure returns a *PollError carrying a failure class; a 200
// with an undecodable body classifies as unreachable (a transient
// shape change is not a fact about the PR — the next poll retries).
func (c *Client) GetPull(ctx context.Context, repo string, ref int) (*Pull, Rate, error) {
	tok, err := c.authorize(ctx)
	if err != nil {
		// The credential could not be minted: the query never went
		// out — a class, never the message. authorize's error is
		// always a *PollError; this stamps the PR number.
		err.(*PollError).PR = ref
		return nil, Rate{}, err
	}
	url := strings.TrimSuffix(c.BaseURL, "/") + "/repos/" + repo + "/pulls/" + strconv.Itoa(ref)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, Rate{}, &PollError{Class: model.PRErrorUnreachable, PR: ref}
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("User-Agent", c.UserAgent)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		// A transport failure (DNS, refused, timeout, TLS): the
		// service is unreachable — a class, never the message.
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
		var pb pullBody
		if err := json.Unmarshal(body, &pb); err != nil {
			return nil, rate, &PollError{Class: model.PRErrorUnreachable, PR: ref}
		}
		sha := pb.MergeSHA
		if sha == "" {
			sha = pb.MergeCommit
		}
		labels := make([]string, 0, len(pb.Labels))
		for _, l := range pb.Labels {
			labels = append(labels, l.Name)
		}
		// The reviewer set: nil in = nil out (the field
		// absent is the not-observed signal — the engine preserves the
		// stored anchor); present = the observed logins, logins the
		// forge did not name dropped.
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
			Number:             pb.Number,
			State:              pb.State,
			Merged:             pb.Merged,
			MergedAt:           pb.MergedAt,
			MergeSHA:           sha,
			HeadSHA:            pb.Head.SHA,
			ChangedFiles:       pb.ChangedFiles,
			Additions:          pb.Additions,
			Deletions:          pb.Deletions,
			Mergeable:          pb.Mergeable,
			UpdatedAt:          pb.UpdatedAt,
			Labels:             labels,
			RequestedReviewers: reviewers,
		}, rate, nil
	case http.StatusUnauthorized:
		return nil, rate, &PollError{Class: model.PRErrorUnauthorized, PR: ref}
	case http.StatusForbidden, http.StatusTooManyRequests:
		// GitHub answers an exhausted primary quota with 403 and a
		// rate-limit body/headers, a secondary limit with 403/429,
		// and bad credentials with 403 "Bad credentials" — the
		// X-RateLimit-Remaining: 0 header (or a rate-limit body) is
		// the tell between "limit" and "token".
		if rate.Remaining == 0 || isRateLimitBody(body) {
			return nil, rate, &PollError{Class: model.PRErrorRateLimited, PR: ref}
		}
		return nil, rate, &PollError{Class: model.PRErrorUnauthorized, PR: ref}
	case http.StatusNotFound:
		// The PR (or the repo) does not exist: a mapping-drift fact,
		// not a query failure worth a storm (design §5).
		return nil, rate, &PollError{Class: model.PRErrorNotFound, PR: ref}
	default:
		// 5xx and the rest: not a fact about the PR — unreachable.
		return nil, rate, &PollError{Class: model.PRErrorUnreachable, PR: ref}
	}
}

// GetCheckRuns reads one commit's check runs (design §9): the
// auto-merge policy's gate input — which of the head commit's check
// runs are completed and successful. One GET, the read-only PAT's
// second permission (checks: read, the §4 PAT revisit). Every failure
// classifies exactly as GetPull's do: a class, never the message.
func (c *Client) GetCheckRuns(ctx context.Context, repo, sha string) ([]CheckRun, Rate, error) {
	tok, err := c.authorize(ctx)
	if err != nil {
		// authorize's error is always a *PollError: pass it through
		// (a class, never the message).
		return nil, Rate{}, err
	}
	url := strings.TrimSuffix(c.BaseURL, "/") + "/repos/" + repo + "/commits/" + sha + "/check-runs"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, Rate{}, &PollError{Class: model.PRErrorUnreachable}
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("User-Agent", c.UserAgent)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, Rate{}, &PollError{Class: model.PRErrorUnreachable}
	}
	defer resp.Body.Close()

	rate := parseRate(resp.Header)
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, rate, &PollError{Class: model.PRErrorUnreachable}
	}
	switch resp.StatusCode {
	case http.StatusOK:
		var cr struct {
			CheckRuns []CheckRun `json:"check_runs"`
		}
		if err := json.Unmarshal(body, &cr); err != nil {
			return nil, rate, &PollError{Class: model.PRErrorUnreachable}
		}
		return cr.CheckRuns, rate, nil
	case http.StatusUnauthorized:
		return nil, rate, &PollError{Class: model.PRErrorUnauthorized}
	case http.StatusForbidden, http.StatusTooManyRequests:
		if rate.Remaining == 0 || isRateLimitBody(body) {
			return nil, rate, &PollError{Class: model.PRErrorRateLimited}
		}
		// 403 without a rate-limit tell: the token lacks the checks
		// permission (the pre-revisit PAT) or the repo scope is wrong —
		// unauthorized, not a transient.
		return nil, rate, &PollError{Class: model.PRErrorUnauthorized}
	case http.StatusNotFound:
		return nil, rate, &PollError{Class: model.PRErrorNotFound}
	default:
		return nil, rate, &PollError{Class: model.PRErrorUnreachable}
	}
}

// GetPullFiles reads a PR's changed files (M13, the sensitive-paths
// gate's read; the line-bound count's per-file shares): the paid
// read of the auto-merge policy's paid chain — the sweep spends it
// ONCE per sweep (the one-read law) and carries it to the policy,
// where the line-bound gate and the sensitive-paths gate consume the
// SAME list (one read, two readers, never two reads). Same read-only
// pull permission, same failure classes as GetPull: a class, never
// the message. The response is the PR's diff file list with each
// file's own additions/deletions (per_page is filesPerPage — the
// file bound is below the page, so a page-complete list suffices for
// the gate; a PR over the file bound is refused by the free gate
// before the read). A FULL page is the truncation signal: the list
// may be partial, and the line-bound gate degrades to the cumulative
// count in that case (fail-closed).
func (c *Client) GetPullFiles(ctx context.Context, repo string, ref int) ([]logic.FileDelta, Rate, error) {
	tok, err := c.authorize(ctx)
	if err != nil {
		// authorize's error is always a *PollError: pass it through
		// (a class, never the message).
		return nil, Rate{}, err
	}
	url := strings.TrimSuffix(c.BaseURL, "/") + "/repos/" + repo + "/pulls/" + strconv.Itoa(ref) + "/files?per_page=" + strconv.Itoa(filesPerPage)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, Rate{}, &PollError{Class: model.PRErrorUnreachable}
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("User-Agent", c.UserAgent)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, Rate{}, &PollError{Class: model.PRErrorUnreachable}
	}
	defer resp.Body.Close()

	rate := parseRate(resp.Header)
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, rate, &PollError{Class: model.PRErrorUnreachable}
	}
	switch resp.StatusCode {
	case http.StatusOK:
		var files []struct {
			Filename  string `json:"filename"`
			Additions int    `json:"additions"`
			Deletions int    `json:"deletions"`
		}
		if err := json.Unmarshal(body, &files); err != nil {
			return nil, rate, &PollError{Class: model.PRErrorUnreachable}
		}
		out := make([]logic.FileDelta, 0, len(files))
		for _, f := range files {
			out = append(out, logic.FileDelta{Path: f.Filename, Additions: f.Additions, Deletions: f.Deletions})
		}
		return out, rate, nil
	case http.StatusUnauthorized:
		return nil, rate, &PollError{Class: model.PRErrorUnauthorized}
	case http.StatusForbidden, http.StatusTooManyRequests:
		if rate.Remaining == 0 || isRateLimitBody(body) {
			return nil, rate, &PollError{Class: model.PRErrorRateLimited}
		}
		// 403 without a rate-limit tell: the token lacks the pull
		// permission or the repo scope is wrong — unauthorized, not a
		// transient.
		return nil, rate, &PollError{Class: model.PRErrorUnauthorized}
	case http.StatusNotFound:
		return nil, rate, &PollError{Class: model.PRErrorNotFound}
	default:
		return nil, rate, &PollError{Class: model.PRErrorUnreachable}
	}
}

// GetPullAuthors reads a PR's distinct commit authors (R2, LIA-725,
// the routing's multi_author condition): the PR's commit list's author
// logins, deduplicated and name-ordered (stable — the record's reason
// renders from them, and the no-churn law needs a stable value). The
// commits endpoint's per_page=30 bound: a PR with more than 30
// commits is the big-diff class the diff_over condition already names
// (the author list beyond the first page cannot change a first-match-
// wins table's answer for the conditions that read it — multi_author
// needs only that MORE THAN ONE author appeared). Same read-only pull
// permission, same failure classes as GetPullFiles: a class, never the
// message.
func (c *Client) GetPullAuthors(ctx context.Context, repo string, ref int) ([]string, Rate, error) {
	tok, err := c.authorize(ctx)
	if err != nil {
		return nil, Rate{}, err
	}
	url := strings.TrimSuffix(c.BaseURL, "/") + "/repos/" + repo + "/pulls/" + strconv.Itoa(ref) + "/commits?per_page=30"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, Rate{}, &PollError{Class: model.PRErrorUnreachable}
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("User-Agent", c.UserAgent)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, Rate{}, &PollError{Class: model.PRErrorUnreachable}
	}
	defer resp.Body.Close()

	rate := parseRate(resp.Header)
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, rate, &PollError{Class: model.PRErrorUnreachable}
	}
	switch resp.StatusCode {
	case http.StatusOK:
		var commits []struct {
			Author struct {
				Login string `json:"login"`
			} `json:"author"`
		}
		if err := json.Unmarshal(body, &commits); err != nil {
			return nil, rate, &PollError{Class: model.PRErrorUnreachable}
		}
		seen := map[string]bool{}
		var out []string
		for _, commit := range commits {
			login := commit.Author.Login
			if login == "" {
				continue // a commit with no author login (a squashed
				// ghost): no identity to count
			}
			if !seen[login] {
				seen[login] = true
				out = append(out, login)
			}
		}
		sort.Strings(out)
		return out, rate, nil
	case http.StatusUnauthorized:
		return nil, rate, &PollError{Class: model.PRErrorUnauthorized}
	case http.StatusForbidden, http.StatusTooManyRequests:
		if rate.Remaining == 0 || isRateLimitBody(body) {
			return nil, rate, &PollError{Class: model.PRErrorRateLimited}
		}
		return nil, rate, &PollError{Class: model.PRErrorUnauthorized}
	case http.StatusNotFound:
		return nil, rate, &PollError{Class: model.PRErrorNotFound}
	default:
		return nil, rate, &PollError{Class: model.PRErrorUnreachable}
	}
}

// ListOpenPulls reads the repo's open PRs (LIA-235, the auto-link's
// discovery read): the one list GET the poller makes per sweep, so the
// sweep can match a PR body's LIA key citation against board rows the
// poller has never seen. Still a pull — one GET, the same read-only
// permission, the same failure classes as GetPull: a class, never the
// message. Per_page=100 is the GitHub default page bound; a repo whose
// open-PR count outruns one page is anomalous for this single-repo
// board, and the sweep's idempotency means the next sweep retries the
// missing tail (documented, not silently truncated).
func (c *Client) ListOpenPulls(ctx context.Context, repo string) ([]Pull, Rate, error) {
	tok, err := c.authorize(ctx)
	if err != nil {
		// A list-level failure names no PR (PR stays 0 — PollError
		// renders the class alone).
		return nil, Rate{}, err
	}
	url := strings.TrimSuffix(c.BaseURL, "/") + "/repos/" + repo + "/pulls?state=open&per_page=100"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, Rate{}, &PollError{Class: model.PRErrorUnreachable}
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("User-Agent", c.UserAgent)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, Rate{}, &PollError{Class: model.PRErrorUnreachable}
	}
	defer resp.Body.Close()

	rate := parseRate(resp.Header)
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, rate, &PollError{Class: model.PRErrorUnreachable}
	}
	switch resp.StatusCode {
	case http.StatusOK:
		var list []pullBody
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, rate, &PollError{Class: model.PRErrorUnreachable}
		}
		out := make([]Pull, 0, len(list))
		for i := range list {
			pb := &list[i]
			sha := pb.MergeSHA
			if sha == "" {
				sha = pb.MergeCommit
			}
			labels := make([]string, 0, len(pb.Labels))
			for _, l := range pb.Labels {
				labels = append(labels, l.Name)
			}
			out = append(out, Pull{
				Number:       pb.Number,
				State:        pb.State,
				Merged:       pb.Merged,
				MergedAt:     pb.MergedAt,
				MergeSHA:     sha,
				HeadSHA:      pb.Head.SHA,
				ChangedFiles: pb.ChangedFiles,
				Additions:    pb.Additions,
				Deletions:    pb.Deletions,
				Mergeable:    pb.Mergeable,
				Body:         pb.Body,
				Labels:       labels,
			})
		}
		return out, rate, nil
	case http.StatusUnauthorized:
		return nil, rate, &PollError{Class: model.PRErrorUnauthorized}
	case http.StatusForbidden, http.StatusTooManyRequests:
		if rate.Remaining == 0 || isRateLimitBody(body) {
			return nil, rate, &PollError{Class: model.PRErrorRateLimited}
		}
		return nil, rate, &PollError{Class: model.PRErrorUnauthorized}
	case http.StatusNotFound:
		return nil, rate, &PollError{Class: model.PRErrorNotFound}
	default:
		return nil, rate, &PollError{Class: model.PRErrorUnreachable}
	}
}

// PRComment is one comment on a PR (LIA-469,
// docs/github-integration.md): the slice the surfacing needs — the ID
// (the cursor's unit), the author, the verbatim body, the html_url
// (the Source: line), and the creation time. The two comment endpoints
// answer the same shape.
type PRComment struct {
	ID      int64
	Author  string
	Body    string
	URL     string
	Created time.Time
}

// prCommentBody is the JSON shape of one comment on both endpoints
// (GitHub's issue comment and review comment objects share the fields
// read here).
type prCommentBody struct {
	ID   int64 `json:"id"`
	User *struct {
		Login string `json:"login"`
	} `json:"user"`
	Body      string     `json:"body"`
	HTMLURL   string     `json:"html_url"`
	CreatedAt *time.Time `json:"created_at"`
}

// ListPRComments reads one PR's comments from one of the two endpoints
// (LIA-469): "issue" is GET /repos/{repo}/issues/{n}/comments, "review"
// is GET /repos/{repo}/pulls/{n}/comments. Still a pull — one GET, the
// same read-only permission, the same failure classes as GetPull: a
// class, never the message. (The endpoint's since parameter is
// deliberately not used: the engine's cursor is an ID, and the ID
// comparison makes the fetch order-independent — design §3.)
func (c *Client) ListPRComments(ctx context.Context, repo string, ref int, endpoint string) ([]PRComment, Rate, error) {
	segment := "issues"
	if endpoint == "review" {
		segment = "pulls"
	}
	tok, err := c.authorize(ctx)
	if err != nil {
		// The credential could not be minted: the query never went
		// out — a class, never the message (the GetPull law).
		err.(*PollError).PR = ref
		return nil, Rate{}, err
	}
	url := strings.TrimSuffix(c.BaseURL, "/") + "/repos/" + repo + "/" + segment + "/" + strconv.Itoa(ref) + "/comments"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, Rate{}, &PollError{Class: model.PRErrorUnreachable, PR: ref}
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("User-Agent", c.UserAgent)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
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
		var list []prCommentBody
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, rate, &PollError{Class: model.PRErrorUnreachable, PR: ref}
		}
		out := make([]PRComment, 0, len(list))
		for i := range list {
			c := &list[i]
			author := ""
			if c.User != nil {
				author = c.User.Login
			}
			created := time.Time{}
			if c.CreatedAt != nil {
				created = *c.CreatedAt
			}
			out = append(out, PRComment{
				ID:      c.ID,
				Author:  author,
				Body:    c.Body,
				URL:     c.HTMLURL,
				Created: created,
			})
		}
		return out, rate, nil
	case http.StatusUnauthorized:
		return nil, rate, &PollError{Class: model.PRErrorUnauthorized, PR: ref}
	case http.StatusForbidden, http.StatusTooManyRequests:
		if rate.Remaining == 0 || isRateLimitBody(body) {
			return nil, rate, &PollError{Class: model.PRErrorRateLimited, PR: ref}
		}
		return nil, rate, &PollError{Class: model.PRErrorUnauthorized, PR: ref}
	case http.StatusNotFound:
		return nil, rate, &PollError{Class: model.PRErrorNotFound, PR: ref}
	default:
		return nil, rate, &PollError{Class: model.PRErrorUnreachable, PR: ref}
	}
}

// parseRate reads X-RateLimit-Remaining; absent/invalid = unknown (-1).
// The reset headers (unix seconds) ride along for the rate-limit
// backoff (M13, LIA-540).
func parseRate(h http.Header) Rate {
	rate := Rate{Remaining: -1}
	if v := h.Get("X-RateLimit-Remaining"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			rate.Remaining = n
		}
	}
	if v := h.Get("X-RateLimit-Reset"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			rate.Reset = time.Unix(n, 0).UTC()
		}
	}
	if v := h.Get("X-RateLimit-Reset-Secondary"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			rate.SecondaryReset = time.Unix(n, 0).UTC()
		}
	}
	return rate
}

// isRateLimitBody is the GitHub rate-limit body tell (the primary-limit
// body carries "API rate limit exceeded"; secondary limits carry
// "secondary rate limit").
func isRateLimitBody(b []byte) bool {
	s := strings.ToLower(string(b))
	return strings.Contains(s, "rate limit")
}

// IsPollError reports whether err is a classified poll failure (the
// poller's backoff logic keys off the class).
func IsPollError(err error) *PollError {
	var pe *PollError
	if errors.As(err, &pe) {
		return pe
	}
	return nil
}
