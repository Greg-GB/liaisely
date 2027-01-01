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
// The forge law sits ABOVE the precedence chain: the
// poller's client speaks GitHub's API, so an artifact URL naming a
// repo on ANOTHER host (the deployment's Gitea mirrors, a GitHub
// Enterprise, an ssh remote off github.com) is that forge's ref — and
// PR numbering is per-forge: the same number on GitHub is a DIFFERENT
// PR. Such a ref is skipped (named on the log, never silent), never
// re-interpreted against GitHub through the fall-through — the
// per-forge collision would report a same-numbered GitHub PR's facts
// against the row (the evidence: a Gitea mirror PR observed
// as GitHub's PR #1, "merged" 18 days before it existed). Observing
// the foreign forge itself (Gitea reads) is the follow-up: the
// artifact ref stays numeric, the URL disambiguates the forge.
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
//
// The forge law answers FIRST: a URL naming a repo on a
// non-GitHub host is that forge's ref — foreign=true marks it and the
// repo is empty. The caller SKIPS the observation (no GET, no report,
// no policy act, no interval steer — nothing was read, nothing failed):
// PR numbering is per-forge, so re-interpreting the foreign number on
// GitHub (the fall-through) reports a same-numbered GitHub PR's facts
// against the row. The skip is named on the log, never silent.
func resolveRepo(configured string, r store.PRArtifactRef, log *slog.Logger) (repo string, foreign bool) {
	if r.URL != "" {
		if host, path, ok := urlHostPath(r.URL); ok && !isGitHubForge(host) && namesRepoPath(path) {
			log.Warn("github poller: artifact url names a foreign forge — observation skipped (pr numbering is per-forge)",
				"board", r.Board, "task", r.Task, "pr", r.PR, "host", host)
			return "", true
		}
		if repo, num, ok := repoFromURL(r.URL); ok {
			if strconv.Itoa(num) != r.PR {
				log.Warn("github poller: artifact url pr number differs from the ref — the ref is the fact identity",
					"board", r.Board, "task", r.Task, "ref", r.PR, "url-repo", repo, "url-pr", num)
			}
			return repo, false
		}
		log.Warn("github poller: artifact url is not a github pr url — falling through to the board binding / configured repo",
			"board", r.Board, "task", r.Task, "pr", r.PR)
	}
	if r.BoardRepo != "" {
		return r.BoardRepo, false
	}
	return configured, false
}

// urlHostPath splits a git remote URL into (host, path) for the two
// shapes this package's URL law already names: http(s) URLs and
// scp-like ssh (git@host:path — the originMatchesRepo form). ok=false
// for anything else (an unparseable URL, no host, or the ssh:// form
// with a port — the fall-through law's domain). The host is
// lowercased: a forge comparison must not hinge on case.
func urlHostPath(raw string) (host, path string, ok bool) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return "", "", false
	}
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		p, err := url.Parse(u)
		if err != nil || p.Hostname() == "" {
			return "", "", false
		}
		return strings.ToLower(p.Hostname()), p.Path, true
	}
	// scp-like ssh: git@host:path — the colon form; no slash before
	// the colon (a user@host carrying a port would have one; the
	// ssh:// form falls through, as today).
	if i := strings.LastIndex(u, ":"); i >= 0 && !strings.Contains(u[:i], "/") {
		hostPart := u[:i]
		if at := strings.LastIndex(hostPart, "@"); at >= 0 {
			hostPart = hostPart[at+1:]
		}
		if hostPart == "" || u[i+1:] == "" {
			return "", "", false
		}
		return strings.ToLower(hostPart), u[i+1:], true
	}
	return "", "", false
}

// isGitHubForge reports whether a host is the poller's forge — the two
// github.com shapes repoFromURL names, case-insensitive (GitHub's
// owner/repo are, and so is the host).
func isGitHubForge(host string) bool {
	return host == "github.com" || host == "www.github.com"
}

// namesRepoPath reports whether a URL path names an owner/repo shape:
// at least two non-empty segments (the repo root or a PR path under
// it). A foreign URL naming NO repo shape (a bare host, a one-segment
// path) is not a forge identity — the fall-through law stands for it.
func namesRepoPath(path string) bool {
	segments := 0
	for _, s := range strings.Split(strings.Trim(path, "/"), "/") {
		if s != "" {
			segments++
		}
	}
	return segments >= 2
}

// giteaObsTarget is the boundary of the forge law's layer 2 (pi's
// design read on the forge-law thread): the
// host->forge RESOLUTION against the configured Gitea endpoint. A
// foreign-forge ref is observable ONLY when its URL's host(:port) names
// the configured forge; the repo returned is the URL's owner/repo — the
// Gitea repo the fact carries (pi's note 2: the forge explicit on the
// fact, distinguishable from a same-numbered GitHub fact).
//
// ok=false — the caller falls to the layer-1 skip (resolveRepo names it
// on the log): a non-matching foreign host (a random gitlab.com is never
// queried through a Gitea client — the client speaks to exactly one
// configured forge), a github.com URL (the forge law's host
// classification stays authoritative: the GitHub forge never rides the
// Gitea client), a URL naming no repo shape, or an unparseable endpoint.
//
// The match is host(:port) equality with port normalization: an absent
// port equals the scheme's default (http 80, https 443), so
// http://host/x and http://host:80/x name the same forge. The host is
// case-insensitive (urlHostPath's law).
func giteaObsTarget(giteaBase, artifactURL string) (repo string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(artifactURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || isGitHubForge(host) {
		return "", false
	}
	g, err := url.Parse(strings.TrimSpace(giteaBase))
	if err != nil || (g.Scheme != "http" && g.Scheme != "https") || g.Hostname() == "" {
		return "", false
	}
	if forgeEndpoint(u) != forgeEndpoint(g) {
		return "", false
	}
	segments := []string{}
	for _, s := range strings.Split(u.Path, "/") {
		if s != "" {
			segments = append(segments, s)
		}
	}
	if len(segments) < 2 {
		return "", false
	}
	return segments[0] + "/" + segments[1], true
}

// forgeEndpoint normalizes a URL to the host:port identity the
// resolution boundary compares (port defaulting per scheme, host
// lowercased).
func forgeEndpoint(u *url.URL) string {
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return strings.ToLower(u.Hostname()) + ":" + port
}
