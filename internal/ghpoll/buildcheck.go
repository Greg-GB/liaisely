// SPDX-License-Identifier: AGPL-3.0-only

// buildcheck.go — the post-merge build check's board-side worker
// (LIA-1213, docs/github-integration.md §9.1). The instance (2026-12-19,
// LIA-1212): two individually-green, git-mergeable PRs merged in sequence
// and MAIN STOPPED COMPILING — the merge gate checks mergeability + the
// file bound + authorship, never that the merge RESULT builds; the break
// was found by luck. This worker is the detection half: after each
// auto-merge, the policy enqueues the merge result and this worker builds
// it on a local checkout — a FAILED build records the build-broken mark
// (the owner-visible signal, delivered by the owner push channel), a
// CLEAN build records the clean observation that ends the episode.
//
// Detection, never gating (acceptance 3 of LIA-1213): the worker runs
// after the merge act and its audit — no merge is ever blocked, delayed,
// or refused by it. The merge has landed before the check starts.
//
// The shape follows the owner push channel's (push.go): one goroutine,
// serial by construction (a checkout has ONE working tree — two checks
// could not share it), the queue the only state. A full queue drops the
// OLDEST pending job: the checks that matter are the NEWEST merge
// results (the tree's state after the latest merge covers every earlier
// ancestor it subsumes), and a stalled policy sweep is the worse failure
// — the drop is a named WARN, visible not noisy.
//
// Opt-in by law (the zero-Config-OFF convention, the LIAISELY_OTEL and
// ownerpush precedents): the checker exists only when the operator names
// BOTH a checkout directory and a build command (LIAISELY_BUILD_CHECK_DIR
// + LIAISELY_BUILD_CHECK_CMD). Startup validation is fail-closed (the
// "a misconfiguration must not watch the wrong repo" law): the directory
// must be a git checkout whose origin names the poller's repo — a
// mismatch disables the check with a named refusal, never a check against
// the wrong tree.
package ghpoll

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
)

const (
	// buildQueueDepth bounds the pending-job queue (the merge rate of a
	// board is a few per day; the depth is the pathological-burst head-
	// room before the drop-oldest law speaks).
	buildQueueDepth = 8
	// buildFetchBranch is the branch the worker fetches before checking
	// out the merge commit: the repo's merge queue targets main (the
	// owner's convention — every merge in history lands there; the
	// engine's own repo included). A repo whose default branch differs
	// needs a config knob — out of scope for the first law.
	buildFetchBranch = "main"
	// buildOutputCap bounds the captured build output the worker holds
	// (the engine caps the recorded detail again at its own bound — the
	// cap here keeps the in-memory hold sane).
	buildOutputCap = 1 << 16 // 64 KiB
	// buildOutputTail is what the worker SENDS on failure: the tail of
	// the captured output (the diagnostic end of a build log — the
	// error summary lands last).
	buildOutputTail = 8192
	// DefaultBuildCheckTimeout bounds one check (fetch + checkout +
	// build): a cold cargo check of a warm-cache repo is minutes; the
	// default is generous, the env knob (LIAISELY_BUILD_CHECK_TIMEOUT)
	// is the operator's.
	DefaultBuildCheckTimeout = 10 * time.Minute
)

// buildCheckJob is one enqueued merge result to check: the row whose PR
// merged, the PR ref, and the merge commit (the sha the checkout must
// build).
type buildCheckJob struct {
	Board string
	Task  string
	PR    string
	SHA   string
}

// BuildChecker is the post-merge build check's worker. One Run goroutine
// drains the queue serially; Enqueue is the policy's non-blocking handoff
// after the merge act. It holds no state beyond the queue.
type BuildChecker struct {
	dir     string
	cmd     string
	timeout time.Duration
	core    *logic.Core
	log     *slog.Logger
	queue   chan buildCheckJob

	// Test hooks (the Merger.HTTP precedent): gitFn runs the git steps,
	// runFn runs the build command. Nil = the real executors.
	gitFn func(ctx context.Context, dir string, args ...string) (string, error)
	runFn func(ctx context.Context, dir, cmd string) (string, error)
}

// NewBuildChecker wires the checker from the poller's config, or returns
// nil (the check OFF) when the operator has not opted in (either the
// directory or the command absent) or the checkout fails validation. A
// validation failure is a NAMED refusal (the issue bridge's precedent):
// the log line says why, the check stays off, and the poller never runs
// silently against the wrong tree.
func NewBuildChecker(cfg Config, core *logic.Core, log *slog.Logger) *BuildChecker {
	dir := strings.TrimSpace(cfg.BuildDir)
	cmd := strings.TrimSpace(cfg.BuildCmd)
	if dir == "" || cmd == "" {
		return nil // not opted in: the zero law
	}
	timeout := cfg.BuildTimeout
	if timeout <= 0 {
		timeout = DefaultBuildCheckTimeout
	}
	b := &BuildChecker{
		dir:     dir,
		cmd:     cmd,
		timeout: timeout,
		core:    core,
		log:     log,
		queue:   make(chan buildCheckJob, buildQueueDepth),
	}
	if err := b.validate(context.Background(), cfg.Repo); err != nil {
		log.Warn("build check disabled: checkout validation failed — the check stays off until it is fixed",
			"dir", dir, "repo", cfg.Repo, "err", err)
		return nil
	}
	log.Info("post-merge build check enabled", "dir", dir, "cmd", cmd, "timeout", timeout.String())
	return b
}

// validate is the fail-closed startup law: the directory must exist, be
// a git checkout, and its origin remote must name the poller's repo. The
// origin comparison is the URL's last two path segments (the https and
// ssh shapes both), case-insensitive (GitHub's owner/repo are).
func (b *BuildChecker) validate(ctx context.Context, repo string) error {
	git := b.gitOrReal()
	out, err := git(ctx, b.dir, "rev-parse", "--git-dir")
	if err != nil {
		return fmt.Errorf("not a git checkout (%s): %w", out, err)
	}
	url, err := git(ctx, b.dir, "remote", "get-url", "origin")
	if err != nil {
		return fmt.Errorf("no origin remote: %w", err)
	}
	if !originMatchesRepo(url, repo) {
		return fmt.Errorf("origin %s does not name the poller's repo %s", strings.TrimSpace(url), repo)
	}
	return nil
}

// gitOrReal returns the injected git executor or the real one.
func (b *BuildChecker) gitOrReal() func(ctx context.Context, dir string, args ...string) (string, error) {
	if b.gitFn != nil {
		return b.gitFn
	}
	return realGit
}

// realGit runs one git command in the checkout and returns its combined
// output (stdout+stderr). The child environment is stripped of GIT_DIR
// and GIT_WORK_TREE: git exports both to the pre-push hook of a LINKED
// worktree, and a child inheriting them judges the -C target against the
// exported gitdir instead of the directory on its own merits —
// `rev-parse --git-dir` short-circuits on GIT_DIR (exit 0) and the
// fail-closed premise breaks (LIA-1220). The variables are REMOVED, not
// blanked: git treats an empty GIT_DIR as invalid.
func realGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitEnvStripped()
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

// gitEnvStripped returns the process environment without GIT_DIR and
// GIT_WORK_TREE — the two variables git exports into linked-worktree
// hook children that would redirect `git -C <dir>` discovery (LIA-1220).
func gitEnvStripped() []string {
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if name == "GIT_DIR" || name == "GIT_WORK_TREE" {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// originMatchesRepo reports whether a git remote URL names owner/repo
// (the https and scp-like ssh shapes; the .git suffix optional; GitHub's
// owner/repo are case-insensitive).
func originMatchesRepo(url, repo string) bool {
	u := strings.TrimSpace(url)
	u = strings.TrimSuffix(u, ".git")
	// scp-like ssh: git@github.com:owner/repo
	if i := strings.LastIndex(u, ":"); i >= 0 && !strings.Contains(u[:i], "/") {
		u = u[i+1:]
	}
	// path form: take the last two segments
	parts := strings.Split(strings.TrimRight(u, "/"), "/")
	if len(parts) < 2 {
		return false
	}
	got := strings.ToLower(parts[len(parts)-2] + "/" + parts[len(parts)-1])
	return got == strings.ToLower(strings.TrimSpace(repo))
}

// Enqueue hands one merge result to the worker (the policy's non-blocking
// handoff after the merge act). A full queue drops the OLDEST pending
// job — the newest merge results are the ones whose tree state matters
// (a newer merge subsumes its ancestors), and a stalled policy sweep is
// the worse failure. The drop is a named WARN (visible, not noisy).
func (b *BuildChecker) Enqueue(j buildCheckJob) {
	select {
	case b.queue <- j:
		return
	default:
	}
	select {
	case dropped := <-b.queue:
		b.log.Warn("build check queue full: dropped the oldest pending job for the newest merge result",
			"board", dropped.Board, "dropped_task", dropped.Task, "dropped_pr", dropped.PR,
			"task", j.Task, "pr", j.PR)
	default:
		// Raced free: try again, and if it is full again, skip the
		// drop (the next enqueue will speak).
	}
	select {
	case b.queue <- j:
	default:
		b.log.Warn("build check queue full: skipped the enqueue",
			"board", j.Board, "task", j.Task, "pr", j.PR)
	}
}

// Run drives the worker until ctx is done: one check at a time, the
// queue the only state (the owner push channel's shape).
func (b *BuildChecker) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-b.queue:
			b.check(ctx, j)
		}
	}
}

// check runs one merge result's check and records the outcome: a
// FAILURE records the build-broken mark (the engine caps the detail and
// the worker redacts it first — the no-secrets-in-logs law); a CLEAN
// result records the clean observation. A recording refusal is a WARN
// (the merge has landed; the board-side anomaly is the log's job, the
// RecordAutoMergeFailed precedent).
func (b *BuildChecker) check(ctx context.Context, j buildCheckJob) {
	cctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	detail, err := b.runCheck(cctx, j.SHA)
	if err == nil {
		if err := b.core.RecordBuildClean(cctx, j.Board, j.Task, model.BuildCleanRecord{
			PR: j.PR, MergeCommit: j.SHA,
		}); err != nil {
			b.log.Warn("build check: clean record refused", "board", j.Board, "task", j.Task, "pr", j.PR, "err", err)
		}
		return
	}
	// The failure: redact, then record (the detail is the output tail —
	// build logs echo request headers on auth failures, the merger's
	// redaction law). Per-LINE redaction keeps the line structure (and
	// with it the tail's position: the diagnostic end stays at the end —
	// the merger's whole-string 200-char cap would eat it).
	detail = redactBuildOutput(cappedTail(detail, buildOutputTail))
	if err := b.core.RecordBuildBroken(cctx, j.Board, j.Task, model.BuildBrokenRecord{
		PR: j.PR, MergeCommit: j.SHA, Detail: detail,
	}); err != nil {
		b.log.Warn("build check: broken record refused", "board", j.Board, "task", j.Task, "pr", j.PR, "err", err)
	}
	b.log.Warn("build check: merge result is RED", "board", j.Board, "task", j.Task, "pr", j.PR,
		"merge_commit", j.SHA, "err", err)
}

// runCheck is the check itself: fetch the merge branch, detach the
// checkout at the merge commit, run the build command in it. Any step's
// failure is the check's failure (the git error or the build output is
// the detail — visible, never silent).
func (b *BuildChecker) runCheck(ctx context.Context, sha string) (string, error) {
	git := b.gitOrReal()
	if out, err := git(ctx, b.dir, "fetch", "origin", buildFetchBranch); err != nil {
		return out, fmt.Errorf("git fetch origin %s: %w", buildFetchBranch, err)
	}
	if out, err := git(ctx, b.dir, "checkout", "--detach", sha); err != nil {
		return out, fmt.Errorf("git checkout %s: %w", sha, err)
	}
	run := b.runFn
	if run == nil {
		run = realBuild
	}
	out, err := run(ctx, b.dir, b.cmd)
	if err != nil {
		var execErr *exec.ExitError
		if errors.As(err, &execErr) {
			return out, fmt.Errorf("build command %q exited %d", b.cmd, execErr.ExitCode())
		}
		return out, fmt.Errorf("build command %q: %w", b.cmd, err)
	}
	return out, nil
}

// realBuild runs the operator's build command in the checkout via the
// system shell (the command is the operator's own config — trusted input;
// the shell form lets it carry pipes and flags the way ci.sh does). The
// output is captured up to buildOutputCap.
func realBuild(ctx context.Context, dir, command string) (string, error) {
	c := exec.CommandContext(ctx, "sh", "-c", command)
	c.Dir = dir
	var buf bytes.Buffer
	c.Stdout = &buf
	c.Stderr = &buf
	err := c.Run()
	return cappedTail(buf.String(), buildOutputCap), err
}

// cappedTail keeps the last n bytes of s (the diagnostic end).
func cappedTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// redactBuildOutput applies the merger's credential-shape redaction to
// build output PER LINE: the shapes are single-line matches by
// construction (the merger's regexes never cross a newline), and the
// per-line form keeps the line structure — with it the tail's position
// (the diagnostic end stays at the end; redactTokenShapes' whole-string
// 200-char cap would otherwise eat it). A pathological single-line
// output is capped per line at 200 chars (the message-snippet law);
// build logs are line-shaped in practice.
func redactBuildOutput(s string) string {
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		lines[i] = redactTokenShapes(ln)
	}
	return strings.Join(lines, "\n")
}
