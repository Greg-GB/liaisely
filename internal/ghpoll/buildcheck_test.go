// SPDX-License-Identifier: AGPL-3.0-only

// buildcheck_test.go — the post-merge build check's board-side law
// (LIA-1213, docs/github-integration.md §9.1): the zero-config OFF
// law (either of dir/cmd absent = off), the fail-closed startup
// validation (the checkout must be a git repo whose origin names the
// poller's repo — a mismatch is a named refusal, the check stays off),
// the origin match shapes, the queue's drop-oldest law (the newest
// merge result subsumes its ancestors), and the check's record path
// (a RED build writes the build-broken mark with a redacted detail
// tail; a GREEN build writes the clean observation).
package ghpoll

import (
	"context"
	"errors"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// initTestRepo creates a real git checkout in a temp dir with the given
// origin remote ("" = no remote). The validation law runs against real
// git — the hermetic injection covers the executor seams, the startup
// law covers the real thing.
func initTestRepo(t *testing.T, origin string) string {
	t.Helper()
	dir := t.TempDir()
	args := [][]string{{"init", "-q", dir}}
	if origin != "" {
		args = append(args, []string{"-C", dir, "remote", "add", "origin", origin})
	}
	for _, a := range args {
		cmd := exec.Command("git", a...)
		// LIA-1220: the fixture's git commands must judge their target
		// on its own merits even when the test process runs under an
		// exported GIT_DIR (the linked-worktree hook shape) — otherwise
		// `git -C <tmp>` short-circuits onto the exported gitdir and the
		// fixture mutates (or fails against) the wrong repo.
		cmd.Env = gitEnvStripped()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
	return dir
}

// TestOriginMatchesRepo — the origin comparison: the https and scp-like
// ssh shapes, the .git suffix optional, owner/repo case-insensitive.
func TestOriginMatchesRepo(t *testing.T) {
	cases := []struct {
		url  string
		repo string
		want bool
	}{
		{"https://github.com/Greg-GB/liaisely.git", "Greg-GB/liaisely", true},
		{"https://github.com/Greg-GB/liaisely", "Greg-GB/liaisely", true},
		{"git@github.com:Greg-GB/liaisely.git", "Greg-GB/liaisely", true},
		{"ssh://git@github.com/Greg-GB/liaisely.git", "Greg-GB/liaisely", true},
		{"https://github.com/greg-gb/Liaisely", "Greg-GB/liaisely", true},
		{"https://github.com/other/repo", "Greg-GB/liaisely", false},
		{"https://github.com/Greg-GB/liaisely-x", "Greg-GB/liaisely", false},
		{"https://gitlab.com/Greg-GB/liaisely", "Greg-GB/liaisely", true}, // host-blind: owner/repo names the repo
		{"", "Greg-GB/liaisely", false},
		{"not-a-url", "Greg-GB/liaisely", false},
	}
	for _, c := range cases {
		if got := originMatchesRepo(c.url, c.repo); got != c.want {
			t.Errorf("originMatchesRepo(%q, %q) = %v, want %v", c.url, c.repo, got, c.want)
		}
	}
}

// TestBuildCheckerZeroOff — the opt-in law: the checker exists only
// when BOTH the directory and the command are named.
func TestBuildCheckerZeroOff(t *testing.T) {
	cfg := Config{Token: "tok", Repo: "Greg-GB/liaisely"}
	if b := NewBuildChecker(cfg, nil, discardLog()); b != nil {
		t.Fatal("empty dir+cmd must be off (the zero law)")
	}
	cfg.BuildDir = "/srv/checkout"
	if b := NewBuildChecker(cfg, nil, discardLog()); b != nil {
		t.Fatal("dir without cmd must be off (the zero law)")
	}
	cfg.BuildCmd = "go build ./..."
	if b := NewBuildChecker(cfg, nil, discardLog()); b != nil {
		t.Fatal("cmd without a valid checkout must be off (the fail-closed law)")
	}
}

// TestBuildCheckerValidationFailClosed — the startup law: a directory
// that is not a git checkout, and a checkout whose origin names a
// DIFFERENT repo, both disable the check with a named refusal (the log
// line says why). The valid checkout wires the checker, with the
// documented default timeout when the env knob is absent.
func TestBuildCheckerValidationFailClosed(t *testing.T) {
	cfg := Config{Token: "tok", Repo: "Greg-GB/liaisely", BuildCmd: "true"}

	// Not a git checkout.
	cfg.BuildDir = t.TempDir()
	logBuf := &strings.Builder{}
	logger := slog.New(slog.NewTextHandler(w{t, logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if b := NewBuildChecker(cfg, nil, logger); b != nil {
		t.Fatal("a non-checkout dir must refuse (fail-closed)")
	}
	if !strings.Contains(logBuf.String(), "build check disabled") {
		t.Errorf("refusal not named in the log: %q", logBuf.String())
	}

	// A checkout of the WRONG repo.
	cfg.BuildDir = initTestRepo(t, "https://github.com/someone/elsewhere.git")
	logBuf.Reset()
	if b := NewBuildChecker(cfg, nil, logger); b != nil {
		t.Fatal("an origin mismatch must refuse (fail-closed)")
	}
	if !strings.Contains(logBuf.String(), "build check disabled") {
		t.Errorf("refusal not named in the log: %q", logBuf.String())
	}

	// The RIGHT repo: the checker wires, the timeout defaults.
	cfg.BuildDir = initTestRepo(t, "git@github.com:Greg-GB/liaisely.git")
	b := NewBuildChecker(cfg, nil, discardLog())
	if b == nil {
		t.Fatal("a matching checkout must wire the checker")
	}
	if b.timeout != DefaultBuildCheckTimeout {
		t.Errorf("timeout = %v, want the default %v", b.timeout, DefaultBuildCheckTimeout)
	}
	if b.cmd != "true" || b.dir != cfg.BuildDir {
		t.Errorf("checker = %+v, want the config's dir+cmd", b)
	}

	// The timeout knob.
	cfg.BuildTimeout = 90 * time.Second
	b = NewBuildChecker(cfg, nil, discardLog())
	if b == nil || b.timeout != 90*time.Second {
		t.Fatalf("timeout knob = %+v, want 90s", b)
	}
}

// TestBuildCheckerValidationFailClosedUnderGitDir — LIA-1220 regression:
// git exports GIT_DIR and GIT_WORK_TREE to the pre-push hook of a LINKED
// worktree, and every test binary inherits them. The fail-closed premise
// — a fresh t.TempDir() is not a checkout — must hold regardless: realGit
// strips the exported variables from the child environment, so
// `git -C <dir>` judges the directory on its own merits. The export points
// at a REAL checkout whose origin matches cfg.Repo — the shape a worktree
// hook actually carries: with the export present in the child environment,
// rev-parse --git-dir short-circuits on GIT_DIR (exit 0) and the origin
// read succeeds, so the checker wires and this test fails (the pre-fix
// behavior). A test-side t.Setenv("GIT_DIR", "") is NOT the fix: git
// treats an empty GIT_DIR as invalid.
func TestBuildCheckerValidationFailClosedUnderGitDir(t *testing.T) {
	checkout := initTestRepo(t, "git@github.com:Greg-GB/liaisely.git")
	t.Setenv("GIT_DIR", filepath.Join(checkout, ".git"))
	t.Setenv("GIT_WORK_TREE", checkout)

	cfg := Config{Token: "tok", Repo: "Greg-GB/liaisely", BuildCmd: "true"}
	cfg.BuildDir = t.TempDir() // not a checkout
	logBuf := &strings.Builder{}
	logger := slog.New(slog.NewTextHandler(w{t, logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if b := NewBuildChecker(cfg, nil, logger); b != nil {
		t.Fatal("a non-checkout dir must refuse even with GIT_DIR exported (LIA-1220)")
	}
	if !strings.Contains(logBuf.String(), "build check disabled") {
		t.Errorf("refusal not named in the log: %q", logBuf.String())
	}
}

// w adapts a strings.Builder + testing.T to io.Writer (the logger sink
// of the validation-refusal assertions).
type w struct {
	t   *testing.T
	buf *strings.Builder
}

func (w w) Write(p []byte) (int, error) { return w.buf.Write(p) }

// TestBuildCheckerEnqueueDropOldest — the queue law: a full queue drops
// the OLDEST pending job (the newest merge result subsumes its
// ancestors — the tree's state after the latest merge covers every
// earlier one); the drop is a named WARN.
func TestBuildCheckerEnqueueDropOldest(t *testing.T) {
	b := &BuildChecker{queue: make(chan buildCheckJob, buildQueueDepth), log: discardLog()}
	for i := 0; i < buildQueueDepth; i++ {
		b.Enqueue(buildCheckJob{Board: "t", Task: "T-1", PR: "1", SHA: "sha-0"})
	}
	// Full: one more drops the oldest and lands the newest.
	b.Enqueue(buildCheckJob{Board: "t", Task: "T-1", PR: "99", SHA: "sha-new"})
	if len(b.queue) != buildQueueDepth {
		t.Fatalf("queue depth = %d, want %d", len(b.queue), buildQueueDepth)
	}
	got := make([]buildCheckJob, 0, buildQueueDepth)
	for i := 0; i < buildQueueDepth; i++ {
		got = append(got, <-b.queue)
	}
	for i, j := range got[:buildQueueDepth-1] {
		if j.SHA != "sha-0" {
			t.Fatalf("job %d = %+v, want a pre-overflow job", i, j)
		}
	}
	if last := got[buildQueueDepth-1]; last.PR != "99" {
		t.Fatalf("newest job = %+v, want the enqueued merge result (PR 99)", last)
	}
}

// bcEnv is the record-path fixture: one engine, one board, one claimed
// row carrying the PR artifact.
type bcEnv struct {
	ctx   context.Context
	core  *logic.Core
	board string
	task  string
}

func newBCEnv(t *testing.T) *bcEnv {
	t.Helper()
	e := &bcEnv{ctx: context.Background(), board: "t", task: "T-1"}
	db, err := store.Open(filepath.Join(t.TempDir(), "bc.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	e.core = logic.New(db)
	if _, err := e.core.CreateBoard(e.ctx, model.BoardSpec{
		Key: e.board, Name: e.board, Prefix: "T", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create board: %v", err)
	}
	tk, err := e.core.CreateTask(e.ctx, e.board, model.TaskSpec{Title: "build target", Priority: 2}, "setup")
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	e.task = tk.Key
	if _, err := e.core.MoveTask(e.ctx, e.board, e.task, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("move to ready: %v", err)
	}
	if _, err := e.core.ClaimTask(e.ctx, e.board, e.task, "a1"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	st, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	patch := logic.TaskPatch{Artifacts: &[]model.Artifact{{Kind: "pr", Ref: "42"}}}
	if _, err := e.core.PatchTask(e.ctx, e.board, e.task, patch, &st.Task.Version, "a1"); err != nil {
		t.Fatalf("patch: %v", err)
	}
	return e
}

// TestBuildCheckerCheckRecords — the record path, both outcomes: a RED
// build writes the build-broken event + the standing mark (the detail
// is the output tail, redacted); a GREEN build writes the clean
// observation and no mark.
func TestBuildCheckerCheckRecords(t *testing.T) {
	e := newBCEnv(t)

	// The RED outcome: the git steps pass, the build command fails.
	logBuf := &strings.Builder{}
	logger := slog.New(slog.NewTextHandler(w{t, logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	b := &BuildChecker{
		dir: "/unused", cmd: "cargo check", timeout: time.Minute,
		core: e.core, log: logger,
		queue: make(chan buildCheckJob, buildQueueDepth),
		gitFn: func(ctx context.Context, dir string, args ...string) (string, error) { return "", nil },
		runFn: func(ctx context.Context, dir, cmd string) (string, error) {
			return "warning: unused\nerror: could not compile `cursus` due to 3 previous errors\n",
				errors.New("exit status 101")
		},
	}
	b.check(e.ctx, buildCheckJob{Board: e.board, Task: e.task, PR: "42", SHA: "abc1234"})

	task, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if task.Task.AttentionReason == nil ||
		!strings.HasPrefix(*task.Task.AttentionReason, logic.MarkBuildBroken+": abc1234:") {
		t.Fatalf("mark = %v, want the build-broken mark naming the merge", task.Task.AttentionReason)
	}
	if !strings.Contains(*task.Task.AttentionReason, "could not compile") {
		t.Errorf("mark = %q, want the build output's diagnostic end", *task.Task.AttentionReason)
	}
	if !strings.Contains(logBuf.String(), "merge result is RED") {
		t.Errorf("the RED outcome is not named in the log: %q", logBuf.String())
	}

	// The GREEN outcome on a fresh row: the clean observation, no mark.
	e2 := newBCEnv(t)
	green := &BuildChecker{
		dir: "/unused", cmd: "cargo check", timeout: time.Minute,
		core: e2.core, log: discardLog(),
		queue: make(chan buildCheckJob, buildQueueDepth),
		gitFn: func(ctx context.Context, dir string, args ...string) (string, error) { return "", nil },
		runFn: func(ctx context.Context, dir, cmd string) (string, error) { return "ok\n", nil },
	}
	green.check(e2.ctx, buildCheckJob{Board: e2.board, Task: e2.task, PR: "42", SHA: "def5678"})
	got, err := e2.core.GetTask(e2.ctx, e2.board, e2.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.Task.AttentionReason != nil {
		t.Fatalf("mark on a green check = %q, want none", *got.Task.AttentionReason)
	}
}

// TestBuildCheckDetailRedacted — the recorded detail carries no
// credential shape: a build log echoing an authenticated fetch is
// redacted before it reaches the log (the merger's law, per line — the
// tail's position survives).
func TestBuildCheckDetailRedacted(t *testing.T) {
	e := newBCEnv(t)
	secret := "ghp_" + strings.Repeat("Aa1-", 12) // a classic-PAT shape
	b := &BuildChecker{
		dir: "/unused", cmd: "make", timeout: time.Minute,
		core: e.core, log: discardLog(),
		queue: make(chan buildCheckJob, buildQueueDepth),
		gitFn: func(ctx context.Context, dir string, args ...string) (string, error) { return "", nil },
		runFn: func(ctx context.Context, dir, cmd string) (string, error) {
			return "fatal: could not read Username for 'https://github.com': terminal prompts disabled\n" +
					"Authorization: Bearer " + secret + "\nerror: build failed\n",
				errors.New("exit status 2")
		},
	}
	b.check(e.ctx, buildCheckJob{Board: e.board, Task: e.task, PR: "42", SHA: "abc"})

	task, err := e.core.GetTask(e.ctx, e.board, e.task, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	reason := ""
	if task.Task.AttentionReason != nil {
		reason = *task.Task.AttentionReason
	}
	if strings.Contains(reason, secret) || strings.Contains(reason, "ghp_") {
		t.Fatalf("the mark carries the credential shape: %q", reason)
	}
	if !strings.Contains(reason, "[redacted]") {
		t.Errorf("mark = %q, want the redacted shape", reason)
	}
	if !strings.HasSuffix(strings.TrimSpace(reason), "error: build failed") &&
		!strings.Contains(reason, "error: build failed") {
		t.Errorf("mark = %q, want the diagnostic end preserved", reason)
	}
}

// TestBuildCheckerRunCheckGitFailure — the git steps' failure is the
// check's failure (a fetch/checkout error names the step; the check
// records RED with the git output as the detail).
func TestBuildCheckerRunCheckGitFailure(t *testing.T) {
	b := &BuildChecker{
		dir: "/unused", cmd: "true", timeout: time.Minute,
		queue: make(chan buildCheckJob, buildQueueDepth),
		gitFn: func(ctx context.Context, dir string, args ...string) (string, error) {
			if len(args) > 0 && args[0] == "fetch" {
				return "fatal: unable to access 'https://github.com/': Could not resolve host\n",
					errors.New("exit status 128")
			}
			return "", nil
		},
	}
	out, err := b.runCheck(context.Background(), "abc1234")
	if err == nil {
		t.Fatal("a fetch failure must fail the check")
	}
	if !strings.Contains(err.Error(), "git fetch origin main") {
		t.Errorf("err = %v, want the fetch step named", err)
	}
	if !strings.Contains(out, "Could not resolve host") {
		t.Errorf("out = %q, want the git output as the detail", out)
	}
}

// TestPolicyMergesEnqueueBuildCheck — the policy's handoff (LIA-1213):
// after the merge act and its audit, the merged merge result is
// enqueued for the checker. No checker wired (the operator has not
// opted in) = the zero law: the merge path runs untouched (every other
// policy test in this file is that case — they run with build == nil).
func TestPolicyMergesEnqueueBuildCheck(t *testing.T) {
	e := newAutoEnv(t)
	b := &BuildChecker{queue: make(chan buildCheckJob, buildQueueDepth), log: discardLog()}
	e.p.policy.build = b

	e.sweep(t)

	select {
	case j := <-b.queue:
		if j.Board != e.board || j.Task != e.task || j.PR != "42" || j.SHA != "aabbcc" {
			t.Fatalf("job = %+v, want the merged merge result", j)
		}
	default:
		t.Fatal("no build-check job enqueued after the merge")
	}
	if len(b.queue) != 0 {
		t.Fatalf("queue = %d jobs, want the one enqueued", len(b.queue))
	}

	// The zero law: a second env without the checker merges as before.
	e2 := newAutoEnv(t)
	e2.sweep(t)
	if e2.p.policy.build != nil {
		t.Fatal("policy.build wired without the operator's opt-in")
	}
	if e2.merges.Load() != 1 {
		t.Fatalf("merge calls = %d, want 1 (the zero law changes nothing)", e2.merges.Load())
	}
}
