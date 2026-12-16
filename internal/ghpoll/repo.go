// SPDX-License-Identifier: AGPL-3.0-only

// repo.go — the artifact-URL repo resolution: the repo identity a PR
// artifact is observed (and merged) under.
//
// The precedence law (LIA-1034): the artifact's URL carries the repo
// identity when it names one (a kind="pr" artifact's url field), else
// the BOARD's github_repo binding answers (the per-board default — the
// board-level binding between the deployment's credential reach and
// each board's repos), else the configured repo
// (LIAISELY_GITHUB_REPO) — the fallback the single-repo construction
// every historical row and unset board carries, byte-for-byte the
// pre-cross-repo behavior — never an error class, never a silent skip.
//
// The chain is read LIVE per observation (the binding rides the
// sweep's ref read, a join to boards): repointing a board needs no
// restart, and a board that binds nothing reads exactly the old shape.
//
// The client is token-scoped and repo-agnostic (the repo is per-call),
// so one credential serves every repo it can reach: a classic PAT
// under one owner covers every repo that owner can see; the App
// mode's per-repo installation tokens are the durable path for a
// second owner/user. The credential's reach — not the configured
// repo — is the boundary: a URL naming a repo the credential cannot
// see answers not-found/unauthorized, classed like any other query
// failure.
package ghpoll

import (
	"log/slog"
	"net/url"
	"strconv"
	"strings"

	"github.com/Greg-GB/liaisely/internal/store"
)

// repoFromURL extracts the owner/repo and the PR number from a GitHub
// PR html URL (https://github.com/OWNER/REPO/pull/N). ok=false when
// the URL is not an http(s) github.com PR URL of that exact shape —
// the caller falls back to the configured repo (the no-URL law).
func repoFromURL(raw string) (repo string, num int, ok bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", 0, false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", 0, false
	}
	if host := u.Hostname(); host != "github.com" && host != "www.github.com" {
		return "", 0, false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 4 || parts[2] != "pull" || parts[0] == "" || parts[1] == "" {
		return "", 0, false
	}
	n, err := strconv.Atoi(parts[3])
	if err != nil || n <= 0 {
		return "", 0, false
	}
	return parts[0] + "/" + parts[1], n, true
}

// resolveRepo is the repo one artifact ref is observed against, by the
// precedence law (LIA-1034): the artifact URL's owner/repo when the URL
// names a github.com PR (the per-artifact identity), else the board's
// github_repo binding (the per-board default), else the configured repo
// (the deployment's single-repo baseline). A URL whose PR number differs
// from the artifact ref is a data anomaly — the ref is the fact's
// identity (the engine validates it on write) and stands; the anomaly is
// logged for the operator, once per occurrence.
func resolveRepo(configured string, r store.PRArtifactRef, log *slog.Logger) string {
	if r.URL != "" {
		repo, num, ok := repoFromURL(r.URL)
		if ok {
			if strconv.Itoa(num) != r.PR {
				log.Warn("github poller: artifact url pr number differs from the ref — the ref is the fact identity",
					"board", r.Board, "task", r.Task, "ref", r.PR, "url-repo", repo, "url-pr", num)
			}
			return repo
		}
		log.Warn("github poller: artifact url is not a github pr url — falling through to the board binding / configured repo",
			"board", r.Board, "task", r.Task, "pr", r.PR)
	}
	if r.BoardRepo != "" {
		return r.BoardRepo
	}
	return configured
}
