// SPDX-License-Identifier: AGPL-3.0-only

// merger.go — the auto-merge policy's merge act (M11, LIA-130,
// docs/llm-surfaces.md §5, docs/github-integration.md §9).
//
// The one board-side GitHub WRITE, isolated from the poller's read-only
// Client by construction: a separate struct and a single write method.
// The read-only Client has no write methods and no path to gain them
// here; the write capability is the Merger's alone, and its
// credential's blast radius is the one repo's pull-request write scope
// (the classic PAT's `repo` scope, or the app's per-repo permissions —
// §9), never the owner-wide identity.
//
// Failure classification mirrors the poller's law: a CLASS, never the
// message (a message carries the URL and the token shape). The merge
// classes name the failure shape for the policy's log line and audit
// note; unlike the poller's error observations, a failed merge changes
// nothing on the board (no fact, no event, no interval steering — the
// row simply stays in the owner's queue). The operator-facing detail
// (M12, LIA-238) rides the MergeError's Status + Message fields — a
// redacted snippet safe for the log line — because the class alone
// cannot tell a GitHub 404 from an intermediary's 404.
package ghpoll

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

// Merge failure classes (design §9): what a failed merge act WAS.
// "conflict" (405) is the expected one in the race case — a branch
// conflicted between the mergeability read and the merge call; the
// policy leaves the row for the owner and the next sweep re-evaluates.
const (
	MergeConflict    = "conflict"
	MergeForbidden   = "forbidden"    // 403: the token's scope is wrong or the repo is not its scope
	MergeRateLimited = "rate-limited" // 403 with the rate-limit tell / 429
	MergeNotFound    = "not-found"    // 404: the PR or repo is gone
	MergeUnreachable = "unreachable"  // transport failure, 5xx, or an unexpected shape
)

// MergeError is a failed merge act, classified: Err() is safe to log
// (the class and the PR number, never a URL or a token shape). Status
// and Message (M12, LIA-238) carry the HTTP-level detail for the
// operator's WARN line: the response status (0 = no response at all —
// a transport failure) and a redacted, capped snippet of the response
// body. The classification (Class) is unchanged by them: the class is
// the vocabulary, the detail is the diagnosis aid.
type MergeError struct {
	Class   string
	PR      int
	Status  int
	Message string
}

// Error implements error.
func (e *MergeError) Error() string {
	return fmt.Sprintf("github merge: PR %d: %s", e.PR, e.Class)
}

// messageSnippet is the operator-readable snippet of a failure response
// body: the JSON "message" field when the body is a JSON object carrying
// one (GitHub's error shape), else the raw body. Token shapes are
// redacted before capping (no-secrets-in-logs law: an intermediary's
// error page can echo the request's Authorization header).
func messageSnippet(body []byte) string {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err == nil {
		if s, ok := m["message"].(string); ok && s != "" {
			return redactTokenShapes(s)
		}
	}
	return redactTokenShapes(string(body))
}

// redactTokenShapes replaces credential shapes with [redacted] and caps
// the result at 200 chars: GitHub classic PATs (ghp_/gho_/ghu_/ghs_/
// ghr_ + a long alphanumeric run), fine-grained PATs (github_pat_...),
// JWTs (three base64url segments — the app installation token shape),
// and Bearer header values.
func redactTokenShapes(s string) string {
	s = reClassicPAT.ReplaceAllString(s, "[redacted]")
	s = reFineGrainedPAT.ReplaceAllString(s, "[redacted]")
	s = reJWT.ReplaceAllString(s, "[redacted]")
	s = reBearer.ReplaceAllString(s, "Bearer [redacted]")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

var (
	reClassicPAT     = regexp.MustCompile(`\bgh[opsu]r?_[A-Za-z0-9]{16,}`)
	reFineGrainedPAT = regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{16,}`)
	reJWT            = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}(\.[A-Za-z0-9_-]{8,})?`)
	reBearer         = regexp.MustCompile(`\bBearer\s+[A-Za-z0-9._~+/=-]{16,}`)
)

// IsMergeError reports whether err is a classified merge failure.
func IsMergeError(err error) *MergeError {
	var me *MergeError
	if errors.As(err, &me) {
		return me
	}
	return nil
}

// Merger performs the merge act with the merge credential. One method,
// one endpoint: PUT /repos/{repo}/pulls/{n}/merge.
type Merger struct {
	BaseURL string // https://api.github.com (test hook)
	Token   string // the operator's merge PAT (repo-scoped pull-request write, §9)
	// TokenFunc, when non-nil, is consulted for a fresh bearer on the
	// merge act — the app credential mode (LIA-168): the static Token
	// is then ignored (the installation token carries the app's
	// pull-requests: write permission and self-refreshes).
	TokenFunc func(ctx context.Context) (string, error)
	UserAgent string
	HTTP      *http.Client
}

// authorize returns the bearer for the merge act: TokenFunc (the app
// credential mode) when set, else the static Token. A mint failure
// classifies by the merge law: an unreachable mint (transport/5xx)
// is MergeUnreachable (the next sweep re-evaluates), a refused mint
// (a bad key/ID/permission) is MergeForbidden. A class, never the
// message.
func (m *Merger) authorize(ctx context.Context) (string, error) {
	if m.TokenFunc == nil {
		return m.Token, nil
	}
	tok, err := m.TokenFunc(ctx)
	if err == nil {
		return tok, nil
	}
	var me *MintError
	if errors.As(err, &me) {
		if me.Unreachable {
			return "", &MergeError{Class: MergeUnreachable}
		}
		return "", &MergeError{Class: MergeForbidden}
	}
	return "", &MergeError{Class: MergeForbidden}
}

// NewMerger builds a Merger with the same sane defaults as the read
// client (10s timeout — a merge is one small POST).
func NewMerger(token string) *Merger {
	return &Merger{
		BaseURL:   DefaultBaseURL,
		Token:     token,
		UserAgent: "liaisely-board-merge",
		HTTP:      &http.Client{Timeout: 10 * time.Second},
	}
}

// MergePull merges one open PR with the SQUASH method and returns the
// resulting commit SHA (the merge response's "sha"). Squash, not the
// default merge commit: every merge in this repo's history is a single
// commit carrying the PR title ("... (#N)") — the owner's convention,
// and the machine's act matches the record it appends to.
func (m *Merger) MergePull(ctx context.Context, repo string, ref int) (string, error) {
	tok, err := m.authorize(ctx)
	if err != nil {
		// authorize's error is always a *MergeError; this stamps the
		// PR number.
		err.(*MergeError).PR = ref
		return "", err
	}
	url := m.BaseURL + "/repos/" + repo + "/pulls/" + strconv.Itoa(ref) + "/merge"
	payload, _ := json.Marshal(map[string]string{"merge_method": "squash"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(payload))
	if err != nil {
		return "", &MergeError{Class: MergeUnreachable, PR: ref}
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("User-Agent", m.UserAgent)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.HTTP.Do(req)
	if err != nil {
		// No response at all: status 0, the transport error is the
		// snippet (redacted, capped — no-secrets-in-logs).
		return "", &MergeError{Class: MergeUnreachable, PR: ref, Status: 0,
			Message: redactTokenShapes(err.Error())}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", &MergeError{Class: MergeUnreachable, PR: ref,
			Status: resp.StatusCode, Message: redactTokenShapes(err.Error())}
	}
	switch resp.StatusCode {
	case http.StatusOK:
		var mb struct {
			Sha    string `json:"sha"`
			Merged bool   `json:"merged"`
		}
		if err := json.Unmarshal(body, &mb); err != nil || !mb.Merged || mb.Sha == "" {
			// A 200 that is not a merged response is a shape anomaly —
			// treat it as unreachable (retryable on the next sweep),
			// never guess a commit.
			return "", &MergeError{Class: MergeUnreachable, PR: ref,
				Status:  resp.StatusCode,
				Message: "malformed merge response: " + messageSnippet(body)}
		}
		return mb.Sha, nil
	case http.StatusUnauthorized:
		return "", &MergeError{Class: MergeForbidden, PR: ref,
			Status: resp.StatusCode, Message: messageSnippet(body)}
	case http.StatusForbidden, http.StatusTooManyRequests:
		if isRateLimitBody(body) {
			return "", &MergeError{Class: MergeRateLimited, PR: ref,
				Status: resp.StatusCode, Message: messageSnippet(body)}
		}
		return "", &MergeError{Class: MergeForbidden, PR: ref,
			Status: resp.StatusCode, Message: messageSnippet(body)}
	case http.StatusMethodNotAllowed:
		// 405 "Pull Request is not mergeable": the branch conflicted.
		return "", &MergeError{Class: MergeConflict, PR: ref,
			Status: resp.StatusCode, Message: messageSnippet(body)}
	case http.StatusNotFound:
		return "", &MergeError{Class: MergeNotFound, PR: ref,
			Status: resp.StatusCode, Message: messageSnippet(body)}
	default:
		return "", &MergeError{Class: MergeUnreachable, PR: ref,
			Status: resp.StatusCode, Message: messageSnippet(body)}
	}
}
