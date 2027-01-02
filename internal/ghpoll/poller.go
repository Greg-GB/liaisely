// SPDX-License-Identifier: AGPL-3.0-only

// poller.go — the board-side hybrid PR poller (M10 Phase 2,
// docs/github-integration.md §2): a safety-net sweep over every
// task carrying a kind="pr" artifact at the base interval, plus
// re-checks when board events land on a PR-carrying task. It reports
// through the engine's poller path (ReportPollerPRFact), so every fact,
// pr-fact event and R8/R9 wake is the Phase-1 law with the board as the
// observer — the poller is a stricter poller over the same facts, not a
// second system.
//
// Opt-in by law (the LIAISELY_OTEL precedent): a zero Config is OFF —
// the poller never starts and the board makes zero outbound calls
// (byte-for-byte today's convention loop). Activation is the operator's
// LIAISELY_GITHUB_TOKEN env (the PAT's value); the egress question (§0)
// is the operator's one-liner.
//
// One goroutine, no channels: the fast tick tails the durable event log
// (gapless by construction — the same log the dispatcher consumes), the
// slow tick sweeps. A check is one GitHub GET followed by one engine
// report, and re-observation is idempotent at the engine (same state =
// row only), so overlapping interest in one PR costs nothing but a GET.
package ghpoll

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// Failure-policy constants (design §2/§5).
const (
	rateStretch      = 100              // X-RateLimit-Remaining: stretch when the core quota is under this
	stretchInterval  = 5 * time.Minute  // the design's stretched interval
	rateLimitBackoff = 15 * time.Minute // 403/429 with a rate-limit body; also the reset clamp's ceiling
	rateLimitFloor   = 60 * time.Second // the reset clamp's floor: never spin faster than a minute
	stickyInterval   = 5 * time.Minute  // unauthorized / not-found: steady, no storm
	capBackoff       = 5 * time.Minute  // unreachable: exponential, capped
	// sweepBudget is one slow tick's cap on the PR path's GitHub reads
	// (M13, LIA-540): the load scales with the open work, not with the
	// lifetime count of PR refs; the remainder rolls to the next tick.
	// The issue bridge's own reads stay out of the budget (its own
	// opt-in pass, design §10).
	sweepBudget = 20
)

// Config is the poller's opt-in configuration. A zero Config is OFF.
type Config struct {
	Token string // the operator's PAT (env LIAISELY_GITHUB_TOKEN at serve start; rotation = env change + restart, §4)
	// Repo is the owner/repo the poller is CONFIGURED with (design
	// §6): the fallback repo for artifacts that carry no URL (the
	// single-repo construction), the auto-link's discovery scope and
	// the issue bridge's repo. A kind="pr" artifact whose URL names
	// a github.com repo is observed (and merged) against the URL's
	// repo, never this one. REQUIRED when the poller is enabled —
	// there is no default, so a credential without a named repo is a
	// startup refusal (api.New) and can never watch the wrong repo.
	Repo     string
	BaseURL  string        // GitHub REST base (default: DefaultBaseURL; tests point it at a stub)
	Interval time.Duration // safety-net sweep interval (default 60s)
	Fast     time.Duration // event-tail cadence (default 5s)
	// The auto-merge policy's operator config (M11, LIA-137, design
	// §9 — the gate law): the knobs the production gate chain reads.
	// Zero value = the documented defaults (byte-for-byte the LIA-130
	// behavior); the CLI maps the LIAISELY_AUTO_MERGE_* env (the
	// LIAISELY_OTEL transport precedent) onto these fields.
	//
	// NoAutoLabel is the label that opts a row OUT of the [auto] path
	// (default: "no-auto" — default-on since owner decision 2026-11-14:
	// every row is auto-merge-eligible unless the owner opts it out).
	NoAutoLabel string
	// MaxChangedFiles is the diff bound on changed files (default: 20).
	MaxChangedFiles int
	// MaxDiffLines is the diff bound on total lines, additions +
	// deletions (default: 1000).
	MaxDiffLines int
	// BarCheckName is the check-run name the ci-gates gate requires
	// (default: "standing-bar") — or a comma-separated list of names
	// (M13, LIA-494): every listed run must be completed + success on
	// the head commit. The scope-drift run is the non-blocking signal,
	// never a merge gate (owner decision 2026-11-12). The FIRST listed
	// name is the bar the poller's check observation (the CI-failure
	// wake, docs/github-integration.md) watches — the wake law is
	// single-run, and the gate's refusal mark names any failing listed
	// run on the row.
	BarCheckName string
	// Frozen is the operator's kill switch: set, the policy refuses
	// every row (no check-run read, no merge) — the human veto as a
	// gate in the closed vocabulary (default: off).
	Frozen bool
	// AutoMergeOn is the posture of the merge act (the perimeter law,
	// product-direction.md: the board never performs an outbound act
	// unless the operator opts in — the LIAISELY_OTEL precedent):
	// true = the policy's full chain, every gate to the merge (the
	// 2026-11-14 default-on behavior, now an explicit opt-in);
	// false (the default) = the policy runs its read-only gates,
	// records the refusal, and the row parks in the owner's queue —
	// no check-run read, no merge call (the no-auto face, the
	// named reason on the row).
	AutoMergeOn bool

	// App, when non-nil, is the GitHub App credential mode (M12,
	// LIA-168, operations §3): the self-refreshing installation token
	// serves as BOTH the read credential and the merge credential —
	// the app's repo permissions (checks: read, pull requests:
	// read+write) are what the credential grants. When set, Token is
	// ignored (the CLI logs the precedence) and the auto-merge policy
	// is wired (the app credential is an opt-in in its own right).
	App *AppToken

	// Issues, when true, wires the issue bridge (M14, LIA-454,
	// design §10): the slow tick's third pass — the repo's open
	// issues as task seeds, the tracked issues' states observed.
	// Layered on the credential opt-in: no credential, no bridge,
	// whatever this flag says.
	Issues bool
	// IssuesBoard names the bridge's target board (the board's key).
	// Absent: the sole board, when there is exactly one — else a
	// named refusal (logged once, the bridge stays off until the
	// operator names one, design §10.1).
	IssuesBoard string

	// Comments, when true, wires the PR comment surfacing
	// (LIA-469, docs/github-integration.md): the slow tick's fourth
	// pass — the new comments on every PR-carrying row's PR land in
	// the task thread as poller-authored comments. Layered on the
	// credential opt-in: no credential, no surfacing, whatever this
	// flag says.
	Comments bool

	// GiteaBaseURL and GiteaToken are the Gitea observation config
	// (layer 2 of the forge law — the host->forge RESOLUTION
	// boundary, pi's design read on the forge-law thread): a
	// foreign-forge artifact ref is observed through the Gitea client
	// ONLY when its URL's host(:port) names this endpoint; a
	// non-matching foreign host stays skipped (the layer-1 forge law,
	// resolveRepo). ZERO-CONFIG-OFF: both unset = no client = the
	// layer-1 skip byte-for-byte. ALL-OR-NOTHING: the CLI refuses a
	// partial set at startup (the app-credential precedent — a partial
	// credential can never work). The token must be READ-ONLY (token
	// law: the observation client has no write methods; the merge act
	// stays GitHub-only by construction — Policy.consider() skips
	// every foreign ref). Layered on the poller's own credential
	// opt-in: no GitHub credential, no poller, whatever these say (the
	// Issues/Comments layering law).
	GiteaBaseURL string
	GiteaToken   string

	// BuildDir and BuildCmd, when BOTH set, wire the post-merge build
	// check (LIA-1213, docs/github-integration.md §9.1): after each
	// auto-merge the policy enqueues the merge result and the checker
	// builds it on the local checkout at BuildDir — a RED result marks
	// the merged row build-broken (the owner-visible signal), a GREEN
	// result ends the episode. Detection, never gating. Startup
	// validation is fail-closed: the checkout must be a git repo whose
	// origin names Repo, else the check stays off with a named refusal.
	// Layered on the merge act: no auto-merge posture, nothing to check.
	BuildDir string
	// BuildCmd is the operator's build command, run in the checkout via
	// the system shell (the command is the operator's own trusted
	// config — the shell form lets it carry pipes and flags).
	BuildCmd string
	// BuildTimeout bounds one check (fetch + checkout + build); zero =
	// DefaultBuildCheckTimeout.
	BuildTimeout time.Duration
}

// Enabled reports whether the opt-in is set (a read credential of
// either kind: the static PAT or the app credential).
func (c Config) Enabled() bool { return c.Token != "" || c.App != nil }

// Poller is the hybrid poller. It holds no mutable shared state: Run is
// its only caller of the check path, and the interval is its backoff
// state (read by Interval for tests and logs).
type Poller struct {
	db     store.Queryer
	core   *logic.Core
	client *Client
	policy *Policy // nil when the config carries no credential (the policy off)
	// gitea is the Gitea observation client (layer 2 of the forge
	// law): nil when the Gitea config is absent — then every foreign-forge
	// ref takes the layer-1 skip, byte-for-byte. Non-nil: a foreign ref
	// whose host(:port) names the configured forge is observed through
	// it (the host->forge resolution boundary); a non-matching foreign
	// host stays skipped.
	gitea *GiteaClient
	// build is the post-merge build check's worker (LIA-1213): nil when
	// the operator has not opted in or the checkout failed validation
	// (the named refusal at startup). Run starts its goroutine; the
	// policy enqueues merge results for it.
	build    *BuildChecker
	repo     string
	log      *slog.Logger
	base     time.Duration
	fast     time.Duration
	interval time.Duration
	// Liveness (G3, LIA-263): the last-successful-check and start
	// instants as unix nanoseconds. Written only by the Run goroutine
	// (and onSuccess on that same goroutine), read lock-free by the
	// stats and /metrics faces. Zero = never.
	lastSuccessNano atomic.Int64
	startedNano     atomic.Int64
	// The issue bridge (M14, LIA-454): the gate flag, the explicit
	// target board ("" = resolve the sole board), and the once-only
	// refusal log (the bridge stays off until a target exists).
	issues           bool
	issuesBoard      string
	issueBoardWarned bool
	// The comment surfacing (LIA-469): the gate flag.
	comments bool
	// The slow tick's read budget (M13, LIA-540): budgeted is set by
	// slowTick for the duration of one tick; a pass called directly
	// (the tests) runs unbudgeted. budgetLeft counts the reads left.
	budgeted   bool
	budgetLeft int
	// The check observation (docs/github-integration.md, LIA-468): the bar
	// check run's name — the FIRST name of cfg.BarCheckName's list
	// (parseBarChecks), default barCheckName (the policy's constant).
	barCheckName string
	// The late-hold observation (M14, LIA-613): the no-auto label
	// name the poller applies (the configured value or the default) —
	// the poller is the one actor that learns the name; the engine
	// sees only the booleans.
	noAutoLabel string
}

// New wires a Poller from config (cfg must be Enabled; the api layer
// gates on that). A read credential of either kind wires the auto-merge
// policy (design §9): the PAT mode's one credential serves both the
// gate reads and the merge act (single-credential mode, LIA-208 — now
// the only PAT mode), and the app credential serves both by
// construction.
func New(cfg Config, db store.Queryer, core *logic.Core, log *slog.Logger) *Poller {
	repo := cfg.Repo
	base := cfg.Interval
	if base <= 0 {
		base = 60 * time.Second
	}
	fast := cfg.Fast
	if fast <= 0 {
		fast = 5 * time.Second
	}
	client := NewClient(cfg.Token)
	if cfg.BaseURL != "" {
		client.BaseURL = cfg.BaseURL
	}
	if cfg.App != nil {
		// The app credential mode (LIA-168): the installation token
		// self-refreshes, so the client mints per-request instead of
		// holding a creation-time PAT.
		client.TokenFunc = cfg.App.Token
	}
	var policy *Policy
	var build *BuildChecker
	if cfg.Enabled() {
		policy = NewPolicy(cfg, db, core, log)
		log.Info("auto-merge policy enabled", "repo", repo)
		if cfg.App != nil {
			log.Info("github poller: app credential mode (self-refreshing installation token serves read + merge)", "repo", repo)
		}
		// The post-merge build check (LIA-1213): wired off the same
		// config — the checker validates the checkout at startup (a
		// mismatch is a named refusal and the check stays off), and
		// the policy enqueues each merge result for it. Layered on the
		// credential opt-in: no policy, nothing to check.
		if checker := NewBuildChecker(cfg, core, log); checker != nil {
			policy.build = checker
			build = checker
		}
	}
	bars := parseBarChecks(cfg.BarCheckName)
	noAuto := cfg.NoAutoLabel
	if noAuto == "" {
		noAuto = NoAutoLabel
	}
	// The Gitea observation client (layer 2): wired ONLY when the
	// config is complete (the CLI's all-or-nothing startup law makes a
	// partial set unreachable here — the both-fields guard is the
	// defense in depth, and the zero value stays the layer-1 skip).
	var gitea *GiteaClient
	if cfg.GiteaBaseURL != "" && cfg.GiteaToken != "" {
		gitea = &GiteaClient{
			BaseURL:   cfg.GiteaBaseURL,
			Token:     cfg.GiteaToken,
			UserAgent: "liaisely-board-poller",
			HTTP:      &http.Client{Timeout: 10 * time.Second},
		}
		log.Info("gitea observation enabled — foreign refs on the configured forge are observed (host->forge resolution)",
			"endpoint", cfg.GiteaBaseURL)
	}
	return &Poller{
		db: db, core: core, client: client, policy: policy, repo: repo, log: log,
		base: base, fast: fast, interval: base,
		issues: cfg.Issues, issuesBoard: cfg.IssuesBoard, comments: cfg.Comments,
		barCheckName: bars[0], noAutoLabel: noAuto,
		gitea: gitea,
		build: build,
	}
}

// PolicyEnabled reports whether the auto-merge policy is wired
// (the poller's own credential opt-in, design §9).
func (p *Poller) PolicyEnabled() bool { return p.policy != nil }

// Repo is the repo the poller watches (test/verification surface).
func (p *Poller) Repo() string { return p.repo }

// Interval is the current effective interval — the backoff state
// (design §5: the failure table's "poller backs off" is this number).
func (p *Poller) Interval() time.Duration { return p.interval }

// LastSuccess is the instant of the last successful PR check — the
// liveness reading (G3, LIA-263). Zero when the poller has never
// succeeded (up, but blind from the start: every check error-classed).
func (p *Poller) LastSuccess() time.Time {
	if n := p.lastSuccessNano.Load(); n != 0 {
		return time.Unix(0, n).UTC()
	}
	return time.Time{}
}

// Started is the instant Run began (zero when Run has not started).
func (p *Poller) Started() time.Time {
	if n := p.startedNano.Load(); n != 0 {
		return time.Unix(0, n).UTC()
	}
	return time.Time{}
}

// PollAge is how long it has been since the last successful check;
// when it never succeeded, since the poller started — a dead poller
// reads as old from startup, in seconds (G3, LIA-263). Zero when the
// poller has not started (nothing to measure from).
func (p *Poller) PollAge(now time.Time) time.Duration {
	ref := p.LastSuccess()
	if ref.IsZero() {
		ref = p.Started()
	}
	if ref.IsZero() || now.Before(ref) {
		return 0
	}
	return now.Sub(ref)
}

// Run drives the poller until ctx is done. The first sweep is the
// board-restart re-query (design §5: a full re-query on startup —
// idempotent, GitHub's state is the source of truth).
func (p *Poller) Run(ctx context.Context) {
	p.startedNano.Store(time.Now().UTC().UnixNano())
	p.log.Info("github poller running", "repo", p.repo, "sweep", p.base.String(), "event-cadence", p.fast.String())
	if p.build != nil {
		// The post-merge build check's worker (LIA-1213): one
		// goroutine, serial by construction (a checkout has ONE
		// working tree). Lives and dies with the poller.
		go p.build.Run(ctx)
	}
	p.slowTick(ctx)
	cursor, err := store.LastSeq(ctx, p.db)
	if err != nil {
		p.log.Warn("github poller: read event cursor", "err", err)
	}
	fastT := time.NewTicker(p.fast)
	defer fastT.Stop()
	slowT := time.NewTimer(p.interval)
	defer slowT.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-fastT.C:
			p.eventsSince(ctx, &cursor)
		case <-slowT.C:
			p.slowTick(ctx)
			slowT.Reset(p.interval)
		}
	}
}

// slowTick is the slow tick's four passes (LIA-235, LIA-454, LIA-469):
// the auto-link first (a freshly linked row's new artifact ref is in
// the sweep's list for the same tick — the link gets its first state
// check immediately), then the artifact sweep, then the issue bridge
// (the seeds get their first state observation on the NEXT tick — the
// sweep's ref list was read before the seeds landed), then the comment
// surfacing (the new PR comments land in the task threads; the engine
// cursor law makes a re-sweep a no-op). The tick arms the PR path's
// read budget (M13, LIA-540): the passes spend it in run order, and a
// pass that exhausts it stops — the remainder rolls to the next tick.
func (p *Poller) slowTick(ctx context.Context) {
	p.budgeted = true
	p.budgetLeft = sweepBudget
	p.linkSweep(ctx)
	checked, terminal, rolled := p.sweep(ctx)
	p.issueSweep(ctx)
	p.commentSweep(ctx)
	if rolled > 0 {
		p.log.Info("github poller: tick load", "checked", checked,
			"terminal-skipped", terminal, "rolled-over", rolled, "budget", sweepBudget)
	}
}

// prID is the identity a PR fact is stored under (board, task, PR
// ref): the sweep, the event tail and the comment sweep key their
// terminal and dedup sets by it. The artifact URL is NOT part of the
// identity — the same fact row serves the ref whatever URL carries
// it; the URL only decides WHICH repo answers the query.
type prID struct{ board, task, pr string }

func idOf(r store.PRArtifactRef) prID { return prID{r.Board, r.Task, r.PR} }

// sweep is the safety net (design §2): every PR-carrying task, one check
// per PR — except the terminal refs (M13, LIA-540): a ref whose latest
// observed state is terminal (merged, closed) is never re-read. Returns
// the load numbers (checks made, terminal refs skipped, refs rolled
// over when the read budget ran out) for the tick's log line.
func (p *Poller) sweep(ctx context.Context) (checked, terminal, rolled int) {
	refs, err := store.ListPRArtifactRefs(ctx, p.db)
	if err != nil {
		p.log.Warn("github poller: sweep list", "err", err)
		return
	}
	term := p.terminalSet(ctx)
	for _, r := range refs {
		if ctx.Err() != nil {
			return
		}
		if term[idOf(r)] {
			terminal++
			continue
		}
		if !p.mayRead() {
			rolled = len(refs) - checked - terminal
			return
		}
		checked++
		p.check(ctx, r)
	}
	return
}

// terminalSet is the refs whose latest observed state is terminal
// (M13, LIA-540). A merged PR does not un-merge; a closed PR's state
// is settled: re-reading them is pure load. An error-class row (no
// state) is NOT terminal — the failure is transient and the next read
// may well succeed. A query failure degrades to reading everything
// (the old behavior — stickiness must not blind the poller).
func (p *Poller) terminalSet(ctx context.Context) map[prID]bool {
	states, err := store.ListPRFactStates(ctx, p.db)
	if err != nil {
		p.log.Warn("github poller: fact states", "err", err)
		return nil
	}
	out := make(map[prID]bool, len(states))
	for _, s := range states {
		if s.State == model.PRStateMerged || s.State == model.PRStateClosed {
			out[prID{s.Board, s.TaskKey, s.PRRef}] = true
		}
	}
	return out
}

// mayRead reports whether one more GitHub read may be spent this tick
// (M13, LIA-540): a directly-called pass (budgeted false, the tests)
// is unbudgeted; a budgeted pass stops at the cap.
func (p *Poller) mayRead() bool {
	if !p.budgeted {
		return true
	}
	if p.budgetLeft <= 0 {
		return false
	}
	p.budgetLeft--
	return true
}

// eventsSince tails the durable event log since the cursor and re-checks
// the PRs of every task an event touched. ANY event on a PR-carrying
// task is a re-check trigger — a deliberate superset of the design's
// PR-referencing set (claim, review-request comment, done attempt): a
// kind allow-list would silently miss future PR-referencing kinds, and
// an over-check is idempotent and cheap (the sweep is the load-bearing
// part, §2 — the events add latency, not load).
//
// Two load laws bound the re-checks (both keep the superset trigger):
//   - terminal stickiness (M13, LIA-540): a ref whose latest observed
//     state is terminal (merged, closed) is never re-read, whatever the
//     event;
//   - the per-pass dedup (M13, LIA-554): a ref checked once is not
//     re-checked by a later event in the SAME pass — a burst (a run of
//     comments, a mention plus a comment on one task) is one read, not
//     one per event. The tail runs on the fast tick, OUTSIDE the slow
//     tick's read budget, so only stickiness and this bound it. The
//     check is idempotent (the latest observed state wins; a later
//     state arrives on the next tick's sweep), so skipping repeats
//     within one pass loses nothing observable. The set is pass-scoped
//     by construction: the next pass re-checks everything fresh.
func (p *Poller) eventsSince(ctx context.Context, cursor *int64) {
	evs, err := store.ListEvents(ctx, p.db, "", *cursor, 200)
	if err != nil {
		p.log.Warn("github poller: event tail", "err", err)
		return
	}
	term := p.terminalSet(ctx)  // M13, LIA-540: terminal refs are never re-read
	seen := make(map[prID]bool) // M13, LIA-554: this pass's dedup
	// The board bindings ride this pass's refs: the event tail resolves
	// repos by the sweep's law (URL > board > configured), so the refs
	// carry each board's github_repo. One read per board per pass (a
	// burst on one board is one board read — the dedup's spirit), live
	// per pass: repointing a board needs no restart, same law as the
	// sweep's join.
	bindings := make(map[string]string)
	for _, ev := range evs {
		*cursor = ev.Seq
		if ev.TaskKey == nil || *ev.TaskKey == "" {
			continue // board-level event (board-created, workflow-set): no task
		}
		for _, r := range p.taskRefs(ctx, ev.Board, *ev.TaskKey, bindings) {
			if term[idOf(r)] || seen[idOf(r)] {
				continue
			}
			seen[idOf(r)] = true
			p.check(ctx, r)
		}
	}
}

// taskRefs is one task's kind="pr" artifact refs (nil when the task has
// none — the common case — or has gone away: a deleted task's events
// stay in the log, the row does not). The refs carry the board's
// github_repo binding (bindings caches one read per board per pass):
// the resolution law is a pure function of the ref on EVERY wiring —
// the sweep's join (ListPRArtifactRefs) and this tail alike — so a
// URL-less ref on a bound board observes the BOARD's repo, never the
// configured one. The wrong-repo fact would be sticky (merged is
// terminal — the sweep would never re-read it), so the binding has to
// ride the refs here too, not just the sweep's source.
func (p *Poller) taskRefs(ctx context.Context, board, key string, bindings map[string]string) []store.PRArtifactRef {
	t, err := store.GetTaskByBoardKey(ctx, p.db, board, key)
	if err != nil || t == nil {
		if err != nil {
			p.log.Warn("github poller: task lookup", "board", board, "task", key, "err", err)
		}
		return nil
	}
	boardRepo, ok := bindings[board]
	if !ok {
		boardRepo = ""
		b, berr := store.GetBoard(ctx, p.db, board)
		if berr != nil {
			p.log.Warn("github poller: board lookup", "board", board, "err", berr)
		} else if b != nil {
			boardRepo = b.GitHubRepo
		}
		bindings[board] = boardRepo
	}
	var out []store.PRArtifactRef
	for _, a := range t.Artifacts {
		if a.Kind == "pr" {
			out = append(out, store.PRArtifactRef{Board: board, Task: key, PR: a.Ref, URL: a.URL, BoardRepo: boardRepo})
		}
	}
	return out
}

// check is one PR observation: one GitHub GET, one engine report. The
// query repo is resolved per artifact (resolveRepo): the artifact URL's
// repo when it names one, else the board's binding, else the configured
// repo — a cross-repo ref never queries the wrong repo. A failure class
// is reported as an ERROR observation (row only — no state change, no
// wake; design §5) and steers the interval.
func (p *Poller) check(ctx context.Context, r store.PRArtifactRef) {
	ref, err := strconv.Atoi(r.PR)
	if err != nil {
		// Artifact refs are numeric-validated on write; a non-numeric
		// ref is a data anomaly, not a query target.
		p.log.Warn("github poller: non-numeric pr ref", "board", r.Board, "task", r.Task, "ref", r.PR)
		return
	}
	// The layer-2 observation path: when the Gitea config
	// is present, a foreign-forge ref whose host(:port) names the
	// CONFIGURED Gitea forge is observed through the Gitea client (the
	// host->forge resolution boundary, pi's design read on the
	// forge-law thread). A non-matching foreign host falls through to the
	// layer-1 skip below (resolveRepo names it on the log); a github.com
	// ref never reaches this branch (giteaObsTarget refuses the GitHub
	// forge — the host classification stays authoritative).
	if p.gitea != nil {
		if grepo, ok := giteaObsTarget(p.gitea.BaseURL, r.URL); ok {
			p.checkGitea(ctx, r, grepo, ref)
			return
		}
	}
	repo, foreign := resolveRepo(p.repo, r, p.log)
	if foreign {
		// The collision law: the ref lives on the URL's
		// forge and the client speaks GitHub's — a foreign forge's ref
		// is skipped by design. No GET, no report (error or state), no
		// policy act, no interval steer: nothing was read, nothing
		// failed. The skip is named on the resolveRepo log line.
		return
	}
	pr, rate, err := p.client.GetPull(ctx, repo, ref)
	if err != nil {
		pe := IsPollError(err)
		class := model.PRErrorUnreachable
		if pe != nil {
			class = pe.Class
		}
		if _, rerr := p.core.ReportPollerPRFact(ctx, r.Board, r.Task,
			model.PRFactReport{PR: r.PR, ErrorClass: class}); rerr != nil {
			p.log.Warn("github poller: error report", "board", r.Board, "task", r.Task, "pr", r.PR, "class", class, "err", rerr)
		}
		p.onFailure(class, rate)
		return
	}
	rep := model.PRFactReport{PR: r.PR}
	switch {
	case pr.Merged:
		if pr.MergedAt == nil || pr.MergeSHA == "" {
			// A merged PR without the merged evidence is a GitHub
			// anomaly; report nothing — the engine law refuses a
			// merged observation without the evidence, and guessing
			// the evidence is exactly what the engine must not do.
			p.log.Warn("github poller: merged without evidence", "board", r.Board, "task", r.Task, "pr", r.PR)
			return
		}
		rep.State = model.PRStateMerged
		rep.MergedAt = pr.MergedAt
		rep.MergeCommit = pr.MergeSHA
	case pr.State == "open":
		rep.State = model.PRStateOpen
		// The late-hold faces (M14, LIA-613): the label's appearance
		// on both faces as THIS sweep sees it — the PR's GitHub labels and
		// the row's board labels (the poller applies its configured
		// label name; the engine reports only booleans).
		rep.NoAutoPRLabel = hasLabel(pr.Labels, p.noAutoLabel)
		// The forge-side review request: the requested
		// reviewers as THIS sweep sees them — the engine diffs the set
		// against the stored anchor and wakes each newly added
		// registered board agent once.
		rep.RequestedReviewers = pr.RequestedReviewers
		if t, terr := store.GetTaskByBoardKey(ctx, p.db, r.Board, r.Task); terr != nil {
			p.log.Warn("github poller: row label read", "board", r.Board, "task", r.Task, "err", terr)
		} else if t != nil {
			rep.NoAutoRowLabel = hasLabel(t.Labels, p.noAutoLabel)
		}
	default:
		rep.State = model.PRStateClosed
	}
	if _, err := p.core.ReportPollerPRFact(ctx, r.Board, r.Task, rep); err != nil {
		// GitHub answered; the board side refused (the task raced away
		// between the sweep list and the report). No backoff: GitHub
		// was reachable — the interval stands.
		p.log.Warn("github poller: report", "board", r.Board, "task", r.Task, "pr", r.PR, "err", err)
		return
	}
	p.onSuccess(rate)
	// The check observation (docs/github-integration.md, LIA-468): a PR observed
	// OPEN is where the bar check run gates anything, so only it spends
	// the extra GET (a merged or closed PR's fact is terminal; its check
	// runs no longer gate anything — nothing is read, nothing reported).
	var files []logic.FileDelta // the sweep's ONE paid files read (posture on, open PR with a head) — names + the per-file line shares
	var filesReadErr string     // its failure class (the gate inherits it, no second read)
	if rep.State == model.PRStateOpen && pr.HeadSHA != "" {
		p.observeCheck(ctx, r, repo, pr.HeadSHA)
		// The diff observation (R2, LIA-725): the routing's facts (the
		// changed files, the diff size, the commit authors) — the same
		// open-PR-only law (a terminal PR's half gates nothing).
		//
		// The paid-read law (the off-posture precedent, pinned by the
		// policy tests): the observation is part of the paid chain, so
		// it spends its read ONLY when the merge act is on — the off
		// posture spends NO paid read (a board with auto-merge off gets
		// the label-based routing conditions; the file-based ones need
		// the observation, which needs the posture). One read serves
		// all three consumers: the diff observation, the policy's
		// line-bound count (the per-file shares), and the
		// sensitive-paths gate (the names) — one paid read per sweep,
		// never two. The change guard inside observeDiff: the
		// authors read and the report happen only when the head moved.
		// A read failure logs and degrades (no report — the atomic half
		// law) and steers NOTHING: it is an auxiliary read, like the
		// check-runs read (whose failure the interval law excludes).
		if p.policy != nil && p.policy.On() {
			var err error
			files, _, err = p.client.GetPullFiles(ctx, repo, ref)
			if err != nil {
				class := model.PRErrorUnreachable
				if pe := IsPollError(err); pe != nil {
					class = pe.Class
				}
				p.log.Warn("github poller: diff files read", "board", r.Board, "task", r.Task, "pr", r.PR, "class", class, "err", err)
				files = nil
				filesReadErr = class
			}
			p.observeDiff(ctx, r, repo, pr, fileNames(files))
		}
	}
	// The policy's turn: the observation landed (the fact is the
	// record of what GitHub said), so the act may run. The policy's
	// own gate chain re-reads the row (label, status) and the paid
	// gates (check runs) before any merge; a refusal is silent here
	// (its own log lines). The policy never touches the poller's
	// interval (its failures are the policy's, not the observation's).
	// It reuses the sweep's files read (one paid read, the law above).
	if p.policy != nil {
		p.policy.consider(ctx, r, pr, files, filesReadErr)
	}
}

// observeCheck reads the bar check run on the PR's head commit and
// reports its gate-relevant state as a CHECK observation (the fourth
// observation class, docs/github-integration.md, LIA-468) — the source of
// the assignee wake when the run fails. The classification mirrors the
// auto-merge gate (design §9): not completed = pending, completed
// success = success, completed any other conclusion = failed. An ABSENT
// run is no observation — nothing is reported (absence is a board
// proof-mode concern, not a fact about CI). A read failure logs the
// failure class and reports nothing, and steers no interval: the state
// observation already succeeded (GitHub was reachable), and the check
// half simply stays as it was.
func (p *Poller) observeCheck(ctx context.Context, r store.PRArtifactRef, repo, sha string) {
	runs, _, err := p.client.GetCheckRuns(ctx, repo, sha)
	if err != nil {
		pe := IsPollError(err)
		class := model.PRErrorUnreachable
		if pe != nil {
			class = pe.Class
		}
		p.log.Warn("github poller: check-run read", "board", r.Board, "task", r.Task, "pr", r.PR, "class", class, "err", err)
		return
	}
	var bar *CheckRun
	for i := range runs {
		if runs[i].Name == p.barCheckName {
			bar = &runs[i]
			break
		}
	}
	if bar == nil {
		return // absent: no observation
	}
	conclusion := model.PRCheckPending
	if bar.Status == "completed" {
		if bar.Conclusion == "success" {
			conclusion = model.PRCheckSuccess
		} else {
			conclusion = model.PRCheckFailed
		}
	}
	if _, err := p.core.ReportPollerPRFact(ctx, r.Board, r.Task,
		model.PRFactReport{PR: r.PR, CheckName: p.barCheckName, CheckConclusion: conclusion}); err != nil {
		p.log.Warn("github poller: check report", "board", r.Board, "task", r.Task, "pr", r.PR, "err", err)
	}
}

// fileNames projects the sweep's files read to the PR fact's name
// list: the fact carries names only (its shape is the routing's),
// while the per-file line shares stay with the policy's line-bound
// count — one read, each consumer its own slice.
func fileNames(fs []logic.FileDelta) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.Path)
	}
	return out
}

// observeDiff is the diff observation (R2, LIA-725): the PR's
// changed-file list, diff size, and distinct commit authors — the
// routing's facts, reported as the diff half of the PR fact (the
// engine stores it; the routing's diff-touching conditions read it).
//
// The files arrive from the sweep's ONE paid read (the caller's law:
// posture on, open PR with a head) — this function spends only the
// authors read, and only when it is due. The change guard (the
// no-new-calls law): the half is re-read only when the PR's head moved
// since the last diff observation (a new push) — or the half is
// unobserved (the first read). A steady sweep (the head unchanged)
// spends NO GitHub calls at all: the guard is a local pr-facts read.
// A merged/closed PR never comes here (the caller's open-PR law) — a
// terminal PR's half gates nothing.
//
// The half is atomic: a nil files (the read failed) or an authors
// read failure reports NOTHING — a partial half (files without
// authors, or a guessed author list) would be a false observation,
// and a false observation is worse than an absent one (the conditions
// do not fire on what the board has not seen). Failures log and
// degrade; they steer NOTHING (the auxiliary-read law: the
// check-runs failure precedent — the interval is the CORE read's
// signal, and the core read succeeded to get here).
func (p *Poller) observeDiff(ctx context.Context, r store.PRArtifactRef, repo string, pr *Pull, files []string) {
	ref, err := strconv.Atoi(r.PR)
	if err != nil {
		return // non-numeric ref: check() already logged it
	}
	if files == nil {
		// The sweep's read failed (it logged) — the atomic-half law:
		// no files, no report, no authors read.
		return
	}
	old, err := store.GetPRFact(ctx, p.db, r.Board, r.Task, r.PR)
	if err != nil {
		p.log.Warn("github poller: diff guard read", "board", r.Board, "task", r.Task, "pr", r.PR, "err", err)
		return
	}
	// The guard: the head moved (or the half is unobserved) — the fact
	// changed, so the authors read is spent. Same head: nothing new,
	// no call.
	if old != nil && old.HeadSHA == pr.HeadSHA {
		return
	}
	authors, _, err := p.client.GetPullAuthors(ctx, repo, ref)
	if err != nil {
		// The atomic-half law: no authors read, no report (a partial
		// half is a false observation — the absent half is the honest
		// state; the next sweep retries). No steering (the law above).
		p.log.Warn("github poller: diff authors read", "board", r.Board, "task", r.Task, "pr", r.PR, "err", err)
		return
	}
	if _, err := p.core.ReportPollerPRFact(ctx, r.Board, r.Task, model.PRFactReport{
		PR:        r.PR,
		Files:     files,
		DiffFiles: pr.ChangedFiles,
		DiffLines: pr.Additions + pr.Deletions,
		Authors:   authors,
		HeadSHA:   pr.HeadSHA,
	}); err != nil {
		p.log.Warn("github poller: diff report", "board", r.Board, "task", r.Task, "pr", r.PR, "err", err)
	}
}

// onSuccess resets to the base interval — except when the quota header
// says the core limit is near (design §2: back off to 5m when
// X-RateLimit-Remaining < 100).
func (p *Poller) onSuccess(rate Rate) {
	// Liveness stamp (G3, LIA-263): this check observed GitHub — the
	// last successful poll is now.
	p.lastSuccessNano.Store(time.Now().UTC().UnixNano())
	if rate.Remaining >= 0 && rate.Remaining < rateStretch {
		p.setInterval(stretchInterval)
	} else {
		p.setInterval(p.base)
	}
}

// onFailure stretches by class (design §5): a rate limit -> the
// response's reset instant, clamped (or the 15m backoff when the
// header is absent); a bad token -> a steady 5m (sticky, no retry
// storm — the fix is a file swap + restart, §4); a mapping drift
// (not-found) -> 5m (the fix is a human artifact edit, which lands as
// a board event and re-triggers); unreachable -> exponential, capped
// at 5m.
func (p *Poller) onFailure(class string, rate Rate) {
	switch class {
	case model.PRErrorRateLimited:
		p.setInterval(rateLimitInterval(rate))
	case model.PRErrorUnauthorized, model.PRErrorNotFound:
		p.setInterval(stickyInterval)
	default: // unreachable
		cur := p.interval
		if cur < p.base {
			cur = p.base
		}
		next := cur * 2
		if next > capBackoff {
			next = capBackoff
		}
		p.setInterval(next)
	}
}

// rateLimitInterval turns a rate-limited response's reset headers into
// the backoff interval (M13, LIA-540): the secondary reset when present
// (a secondary-limit hit is what actually stalled the read), else the
// primary; clamped to [60s, 15m]; absent headers fall back to the
// fixed backoff.
func rateLimitInterval(rate Rate) time.Duration {
	reset := rate.Reset
	if !rate.SecondaryReset.IsZero() {
		reset = rate.SecondaryReset
	}
	if reset.IsZero() {
		return rateLimitBackoff
	}
	// GitHub sends unix seconds; rounding to the second makes the
	// interval exact (the reset is a second-granularity instant).
	d := time.Until(reset).Round(time.Second)
	if d < rateLimitFloor {
		d = rateLimitFloor
	}
	if d > rateLimitBackoff {
		d = rateLimitBackoff
	}
	return d
}

func (p *Poller) setInterval(d time.Duration) {
	if d == p.interval {
		return
	}
	p.log.Info("github poller: interval", "from", p.interval.String(), "to", d.String())
	p.interval = d
}
