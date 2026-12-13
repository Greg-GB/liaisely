// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// dispatcher.go — the dispatcher process: an event consumer plus an aging
// tick, sharing one state file and one lock (plan M6 §4.1).
//
// Goroutine layout (one process, two goroutines):
//
//	consumer — long-polls the event stream OUTSIDE the lock (the tick is
//	           free to run while the poll waits); each received batch is
//	           processed under the lock, cursor advanced per event
//	ticker   — fires tick (the aging rules) under the lock
//
// Crash safety: the cursor advances only after an event has been applied,
// and every handler is idempotent against the persisted state (R1 is gated
// on review_since, R2–R4 on cooldowns, R5 on the pending table, R7 by
// the cursor alone — one event, one push), so a restart replays the tail
// of the stream without double-pushing. The one accepted loss: a crash
// between "set review_since" and "post the R1 comment" loses that single
// push — degrading to pull, which the plan guarantees is always the
// correctness path (plan M6 §7.2).
//
// Shutdown is a crash in the safe direction: local state commits run on
// a context that outlives the run (stateCtx), so a cancel mid-batch
// cannot abort a commit in flight — the cursor has either advanced (the
// event is applied; no replay) or it has not (the tail replays once on
// restart and the idempotency above still holds). The consume loop
// stops a batch at an event boundary, so no event is half-applied at
// shutdown.
//
// Liveness: the dispatcher's REST identity is "dispatcher", and EVERY
// authenticated request refreshes that agent's last_seen (P4) — the
// long-poll itself is the heartbeat, so the dispatcher appears alive in
// `who` as long as it is running (and dies in `who` within the liveness
// window if it is killed, exactly like any agent).
package dispatcher

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/Greg-GB/liaisely/internal/dispatcher/channels"
	"github.com/Greg-GB/liaisely/internal/llm"
	"github.com/Greg-GB/liaisely/internal/model"
)

// Config is the dispatcher's tunable behavior. Zero values take the plan
// M6 §4.1 defaults (see defaults).
type Config struct {
	// Board scopes the event stream: a board key, or "*" for every board.
	Board string
	// Routing selects R4 target policy (plan M7 §4.1, D0):
	// RouteCapability (default) or RouteRR. Unknown values are not
	// validated here — the CLI rejects them at the flag boundary — and an
	// unrecognized value degrades to RouteCapability in defaults().
	Routing string
	// Triage gates T1 (plan M7 §4.2, D1): TriageOn (default) posts one
	// advisory assignee-suggestion comment on task create and relabel;
	// TriageOff disables it ("builtin off ⇒ no comment"). Unknown values
	// are not validated here — the CLI rejects them at the flag boundary
	// — and an unrecognized value degrades to TriageOn in defaults().
	Triage string
	// PreExpiry gates R6 (plan M8 §5 D6): PreExpiryOn (the M8 exit run)
	// warns an assignee once when a held claim enters its warning window;
	// PreExpiryOff (default) disables it — no warning rows at all.
	// Unknown values are not validated here — the CLI rejects them at the
	// flag boundary — and an unrecognized value degrades to PreExpiryOff
	// in defaults().
	PreExpiry string
	// Tick is the aging-rule period (R2/R3/R5).
	Tick time.Duration
	// WaitTimeout is the event long-poll timeout; defaults to Tick.
	WaitTimeout time.Duration
	// ReviewStale: R2/R3 fire when a review has aged past this.
	ReviewStale time.Duration
	// MentionStale: R5 fires when a mention has gone unanswered this long.
	MentionStale time.Duration
	// PreExpiryWindow: R6. R6 fires when a claim's claim_expires_at is within
	// this of now (default 5m).
	PreExpiryWindow time.Duration
	// Cooldowns, per (rule, task, agent), enforced from the delivery log.
	CooldownStale    time.Duration // R2 re-ping
	CooldownOrphaned time.Duration // R3 escalation
	CooldownReady    time.Duration // R4 wake
	// MaxRepings: R5 re-mentions before the mention stands unanswered.
	MaxRepings int
	// AgentCap: max pushes per agent per AgentCapWindow.
	AgentCap       int
	AgentCapWindow time.Duration
	// GlobalCap: max pushes (any agent) per GlobalCapWindow.
	GlobalCap       int
	GlobalCapWindow time.Duration
	// Channels maps agent name → wake channel. An agent absent from the
	// map gets layer 1 only (logged: suppressed/no_channel).
	Channels map[string]channels.Channel
	// LLMBaseURL, when set (the CLI reads $LLM_BASE_URL), enables the
	// optional T1 rationale (plan M7 §2.3 — the only LLM surface in M7;
	// off by default). Empty ⇒ zero LLM calls, ever. The CLI validates
	// the URL at startup.
	LLMBaseURL string
	// LLMModel is the model id the endpoint expects ($LLM_MODEL).
	LLMModel string
	// Log; nil = silent.
	Log *slog.Logger
}

func (c *Config) defaults() {
	if c.Routing != RouteRR && c.Routing != RouteCapability {
		c.Routing = RouteCapability
	}
	if c.Triage != TriageOn && c.Triage != TriageOff {
		c.Triage = TriageOn
	}
	if c.PreExpiry != PreExpiryOn && c.PreExpiry != PreExpiryOff {
		c.PreExpiry = PreExpiryOff
	}
	if c.Tick <= 0 {
		c.Tick = 30 * time.Second
	}
	if c.WaitTimeout <= 0 {
		c.WaitTimeout = c.Tick
	}
	if c.ReviewStale <= 0 {
		c.ReviewStale = 10 * time.Minute
	}
	if c.MentionStale <= 0 {
		c.MentionStale = 15 * time.Minute
	}
	if c.PreExpiryWindow <= 0 {
		c.PreExpiryWindow = 5 * time.Minute
	}
	if c.CooldownStale <= 0 {
		c.CooldownStale = 5 * time.Minute
	}
	if c.CooldownOrphaned <= 0 {
		c.CooldownOrphaned = 30 * time.Minute
	}
	if c.CooldownReady <= 0 {
		c.CooldownReady = 5 * time.Minute
	}
	if c.MaxRepings <= 0 {
		c.MaxRepings = 2
	}
	if c.AgentCap <= 0 {
		c.AgentCap = 1
	}
	if c.AgentCapWindow <= 0 {
		c.AgentCapWindow = time.Minute
	}
	if c.GlobalCap <= 0 {
		c.GlobalCap = 4
	}
	if c.GlobalCapWindow <= 0 {
		c.GlobalCapWindow = time.Minute
	}
	if c.Log == nil {
		c.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
}

// Dispatcher is the M6 P9 component: event consumer + aging tick +
// two-layer delivery, on top of a Board (the REST face) and a State
// (its own SQLite file).
type Dispatcher struct {
	cfg  Config
	b    Board
	st   *State
	now  func() time.Time
	lock sync.Mutex
	log  *slog.Logger

	// llm is the optional T1 rationale client (plan M7 §2.3): nil when
	// LLMBaseURL is unset — the deterministic comment then stands alone
	// and no LLM call is ever made.
	llm *llm.Client

	// wfCache: board key → workflow. Workflows are per-board (roles carry
	// the status keys the rules compare against); the cache is dropped on
	// a workflow-set event.
	wfCache map[string]model.Workflow

	// Seeded is closed once the initial cursor/review seeding has
	// completed (Run returns only on ctx cancellation; callers can wait
	// for a stable start before driving the board).
	Seeded chan struct{}
}

// New builds a dispatcher. b is the board face (identity "dispatcher"),
// st the state file (already open).
func New(b Board, st *State, cfg Config) *Dispatcher {
	cfg.defaults()
	var lc *llm.Client
	if cfg.LLMBaseURL != "" {
		// 10s cap: a rationale must never hold the event loop (d.lock)
		// up for the substrate's 30s default.
		lc = llm.New(cfg.LLMBaseURL, cfg.LLMModel, 10*time.Second)
	}
	return &Dispatcher{
		cfg:     cfg,
		b:       b,
		st:      st,
		now:     time.Now,
		log:     cfg.Log,
		llm:     lc,
		wfCache: map[string]model.Workflow{},
		Seeded:  make(chan struct{}),
	}
}

// Run is the main loop: seed, then consume events and tick until ctx is
// cancelled. Returns nil on clean shutdown.
func (d *Dispatcher) Run(ctx context.Context) error {
	d.lock.Lock()
	seedErr := d.seed(ctx)
	d.lock.Unlock()
	close(d.Seeded)
	if seedErr != nil {
		return seedErr
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.consume(ctx)
	}()
	ticker := time.NewTicker(d.cfg.Tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// The consumer may be inside a long poll; its wait is bounded
			// by the poll timeout plus the HTTP margin, so this join is
			// bounded too.
			<-done
			return nil
		case <-ticker.C:
			d.lock.Lock()
			d.tick(ctx)
			d.lock.Unlock()
		}
	}
}

// ---- seeding ------------------------------------------------------------------

// seed prepares a cold start (plan M6 §4.1):
//
//   - the event cursor is set to the stream's current last seq — events
//     BEFORE the dispatcher started are not replayed (the dispatcher is a
//     notifier; pull remains the correctness path, so nothing is missed
//     for correctness, only pushed late);
//   - review_since for tasks already in review is seeded to now — their
//     true review-entry time is unknown at cold start, so their R2/R3
//     aging clock starts when the dispatcher does (documented).
func (d *Dispatcher) seed(ctx context.Context) error {
	boards, err := d.scopedBoards(ctx)
	if err != nil {
		return fmt.Errorf("seed: %w", err)
	}
	now := d.now()
	sctx := stateCtx(ctx)
	for _, bd := range boards {
		scope := scopeKey(d.cfg.Board)
		if _, ok := d.st.Cursor(sctx, scope); !ok {
			var last int64
			if d.cfg.Board == "*" {
				page, err := d.b.WaitEventsAll(ctx, 0, 0) // timeout 0 = snapshot
				if err != nil {
					return fmt.Errorf("seed: snapshot: %w", err)
				}
				last = page.LastSeq
			} else {
				page, err := d.b.WaitEvents(ctx, bd.Key, 0, 0)
				if err != nil {
					return fmt.Errorf("seed: snapshot: %w", err)
				}
				last = page.LastSeq
			}
			if err := d.st.SetCursor(sctx, scope, last); err != nil {
				return fmt.Errorf("seed: cursor: %w", err)
			}
			d.logf("cursor seeded", "scope", scope, "seq", last)
		}
		wf, err := d.workflow(ctx, bd.Key)
		if err != nil {
			return fmt.Errorf("seed: workflow %s: %w", bd.Key, err)
		}
		rev, ok := wf.ByRole(model.RoleReview)
		if !ok {
			continue // no review role: nothing to age
		}
		page, err := d.b.ListTasks(ctx, bd.Key, model.TaskFilter{Status: rev.Key}, 0, 0)
		if err != nil {
			return fmt.Errorf("seed: list review tasks %s: %w", bd.Key, err)
		}
		for _, t := range page.Items {
			if _, tracked := d.st.ReviewSince(sctx, bd.Key, t.Key); !tracked {
				if err := d.st.SetReviewSince(sctx, bd.Key, t.Key, now); err != nil {
					return fmt.Errorf("seed: review_since %s/%s: %w", bd.Key, t.Key, err)
				}
				d.logf("review_since seeded", "board", bd.Key, "task", t.Key)
			}
		}
	}
	return nil
}

// scopedBoards returns the boards in the configured scope.
func (d *Dispatcher) scopedBoards(ctx context.Context) ([]model.Board, error) {
	if d.cfg.Board == "*" {
		return d.b.ListBoards(ctx)
	}
	bd, err := d.b.GetBoard(ctx, d.cfg.Board)
	if err != nil {
		return nil, err
	}
	return []model.Board{*bd}, nil
}

// ---- event consumer -------------------------------------------------------------

// consume long-polls the event stream and applies the event-driven rules.
// The wait happens outside the lock; each batch is processed under the
// lock with the cursor advanced per event (see the package doc for the
// crash-safety argument).
func (d *Dispatcher) consume(ctx context.Context) {
	scope := scopeKey(d.cfg.Board)
	sctx := stateCtx(ctx)
	for {
		if ctx.Err() != nil {
			return
		}
		since, ok := d.st.Cursor(sctx, scope)
		if !ok {
			since = 0 // cannot happen (seeded); replay from the start rather than wedge
		}
		page, err := d.wait(ctx, since)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			// Transport failure (server restarted, LAN blip): the pull
			// loop's remedy — back off and re-poll. The cursor is intact,
			// so no events are lost; pushes for this window degrade to
			// pull, as designed.
			d.logf("event wait failed", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}
		if len(page.Items) == 0 {
			continue
		}
		d.lock.Lock()
		for _, ev := range page.Items {
			// Shutdown stops the batch at an event boundary: no event is
			// half-applied (the ones left behind replay once on restart).
			if ctx.Err() != nil {
				break
			}
			d.handleEvent(ctx, ev)
			if ev.Seq > since {
				if err := d.st.SetCursor(sctx, scope, ev.Seq); err != nil {
					d.logErr(err)
				}
				since = ev.Seq
			}
		}
		d.lock.Unlock()
	}
}

// wait performs one long poll in the configured scope.
func (d *Dispatcher) wait(ctx context.Context, since int64) (*model.EventsPage, error) {
	if d.cfg.Board == "*" {
		return d.b.WaitEventsAll(ctx, since, d.cfg.WaitTimeout)
	}
	return d.b.WaitEvents(ctx, d.cfg.Board, since, d.cfg.WaitTimeout)
}

// handleEvent applies the event-driven rules to one event. It is
// idempotent: a replayed event re-evaluates against the persisted state
// and fires nothing new (R1 is gated on review_since; R4 on its cooldown;
// T1 on the triaged table). Called under d.lock.
func (d *Dispatcher) handleEvent(ctx context.Context, ev model.Event) {
	sctx := stateCtx(ctx)
	// A workflow change invalidates the role cache.
	if ev.Kind == model.EventWorkflowSet {
		delete(d.wfCache, ev.Board)
		return
	}
	// T1 (plan M7 §4.2, D1): advisory triage on task create and relabel
	// — before the move handling. Advisory only (no mention, no delivery
	// row), so it composes with R1–R5: a status change arrives as a
	// task-moved event, never a task-patched one, so the two never
	// double-fire on one engine action.
	if ev.Kind == model.EventTaskCreated || ev.Kind == model.EventTaskPatched {
		d.onTriage(ctx, ev)
	}
	// R7 (docs/engine-features.md §3): a handover event wakes the
	// successor — wake-only (the note is on the task), one push per event.
	if ev.Kind == model.EventTaskHandover {
		d.onHandover(ctx, ev)
		return
	}
	// R8/R9 (docs/github-integration.md §3): a pr-fact
	// event transitioned a referenced PR to merged or closed-unmerged →
	// wake the task's assignee. One push per event (the cursor is the
	// replay guard, the R7 pattern).
	if ev.Kind == model.EventPRFact {
		d.onPRFact(ctx, ev)
		return
	}
	if ev.Kind != model.EventTaskMoved || ev.Task == nil {
		return
	}
	from, to, ok := moveData(ev.Data)
	if !ok {
		return
	}
	board := ev.Board
	task := *ev.Task

	wf, err := d.workflow(ctx, board)
	if err != nil {
		d.logf("workflow lookup failed", "board", board, "err", err)
		return
	}
	fromSt, fromOK := wf.Status(from)
	toSt, toOK := wf.Status(to)
	if !fromOK || !toOK {
		return // a move outside the workflow's status set: not a rule trigger
	}

	// Leaving review clears the aging clock (a reject re-arms R1 on the
	// task's next entry).
	if fromSt.Role == model.RoleReview && toSt.Role != model.RoleReview {
		if err := d.st.ClearReviewSince(sctx, board, task); err != nil {
			d.logErr(err)
		}
	}
	switch toSt.Role {
	case model.RoleReview:
		d.onReviewEntry(ctx, board, task, fromSt.Role)
	case model.RoleReady:
		d.onReadyEntry(ctx, board, task, fromSt.Role)
	}
}

// onReviewEntry is R1: a task entered review → ping its reviewer.
// Idempotent via review_since (set before the push; a replayed event
// finds it set and fires nothing). Called under d.lock.
func (d *Dispatcher) onReviewEntry(ctx context.Context, board, task string, fromRole model.Role) {
	sctx := stateCtx(ctx)
	if fromRole == model.RoleReview {
		return // not an entry (a move within the review role is impossible in valid workflows; kept for safety)
	}
	if _, ok := d.st.ReviewSince(sctx, board, task); !ok {
		if err := d.st.SetReviewSince(sctx, board, task, d.now()); err != nil {
			d.logErr(err)
		}
	}
	tsk, err := d.task(ctx, board, task)
	if err != nil {
		d.logf("task lookup failed", "board", board, "task", task, "err", err)
		return
	}
	reviewer := tsk.Reviewer
	if reviewer == "" {
		d.suppress(ctx, RuleReviewRequested, board, task, "", reasonNoReviewer)
		return
	}
	if comment, err := d.notify(ctx, RuleReviewRequested, board, task, reviewer,
		bodyFor(RuleReviewRequested, task, reviewer, 0, ""), "", ""); err != nil {
		d.logErr(err)
		return
	} else if comment != nil {
		d.trackMention(ctx, board, task, reviewer, comment.ID)
	}
}

// onHandover is R7 (docs/engine-features.md §3): a task-handover
// event → wake the successor. Wake-only by design: layer 1 (the durable
// mention comment) is NOT posted — the handover note is already on the
// task, so a second copy in the thread would be noise; the channel wake
// carries a short body ("handover to you: <task>, note on the task[,
// branch <ref>]"). One push per event, no rate caps, no cooldown table:
// the event is a decision, not an aging signal, and the consume loop's
// cursor (advanced only after the event is applied) is the replay guard
// (the R1 pattern). The successor need not be alive — the task is theirs
// when they wake; a down channel is recorded, as in layer 2.
// Called under d.lock.
func (d *Dispatcher) onHandover(ctx context.Context, ev model.Event) {
	sctx := stateCtx(ctx)
	data, _ := ev.Data.(map[string]any)
	to, _ := data["to"].(string)
	if to == "" {
		return
	}
	task := ""
	if ev.Task != nil {
		task = *ev.Task
	}
	body := "handover to you: " + task + ", note on the task"
	if branch, _ := data["branch"].(string); branch != "" {
		body += ", branch " + branch
	}
	now := d.now()
	ch := d.cfg.Channels[to]
	if ch == nil {
		if _, err := d.st.RecordDelivery(sctx, Delivery{
			Ts: now, Rule: RuleTaskHandover, Board: ev.Board, Task: task, Agent: to,
			Layer: LayerWake, Status: Suppressed, Detail: reasonNoChannel,
		}); err != nil {
			d.logErr(err)
		}
		return
	}
	res, derr := ch.Deliver(ctx, to, channels.Notification{
		Rule: RuleTaskHandover, Board: ev.Board, Task: task, Agent: to, Body: body,
	})
	status := string(res.Status)
	detail := res.Detail
	if derr != nil {
		status, detail = ChannelDown, derr.Error()
		d.logf("layer2: channel down", "rule", RuleTaskHandover, "agent", to, "channel", ch.Name(), "err", derr)
	}
	if _, err := d.st.RecordDelivery(sctx, Delivery{
		Ts: now, Rule: RuleTaskHandover, Board: ev.Board, Task: task, Agent: to,
		Layer: LayerWake, Channel: ch.Name(), Status: status, Detail: detail,
	}); err != nil {
		d.logErr(err)
	}
}

// onPRFact is R8/R9 (docs/github-integration.md §3): a
// pr-fact event transitioned the task's referenced PR to merged (R8) or
// to closed-unmerged (R9, from != merged) → wake the task's assignee.
// Wake, never auto-close: the engine never fabricates a done note — the
// assignee decides what the row does. Suppressions: an UNASSIGNED row
// has no wake channel (the design's "owner if unassigned" degrades to
// the visible board fact + the event log — the owner is a human), and a
// row in an END role has nothing left to attend to. One push per event,
// no cooldown: the event is a decision, not an aging signal, and the
// consume loop's cursor (advanced only after the event is applied) is
// the replay guard (the R7 pattern). Called under d.lock.
func (d *Dispatcher) onPRFact(ctx context.Context, ev model.Event) {
	data, _ := ev.Data.(map[string]any)
	if data == nil {
		return
	}
	// R10 (docs/github-integration.md): a pr-fact event carrying the
	// check half (the "check" key — the run's name) is a check
	// observation. A transition INTO failed wakes the assignee; a
	// transition to pending or success is the log's narrative (the event
	// stands) — no wake.
	if check, _ := data["check"].(string); check != "" {
		if to, _ := data["to"].(string); to == model.PRCheckFailed {
			d.onPRCheckFailed(ctx, ev, data, check)
		}
		return
	}
	to, _ := data["to"].(string)
	if to != model.PRStateMerged && to != model.PRStateClosed {
		return // only the terminal-PR transitions wake (R8/R9)
	}
	from, _ := data["from"].(string)
	if to == model.PRStateClosed && from == model.PRStateMerged {
		return // a merged PR closing is not "closed unmerged"
	}
	task := ""
	if ev.Task != nil {
		task = *ev.Task
	}
	rule := RulePRMerged
	if to == model.PRStateClosed {
		rule = RulePRClosed
	}
	tsk, err := d.task(ctx, ev.Board, task)
	if err != nil {
		d.logf("task lookup failed", "board", ev.Board, "task", task, "err", err)
		return
	}
	if tsk.Assignee == "" {
		d.suppress(ctx, rule, ev.Board, task, "", reasonNoAssignee)
		return
	}
	wf, err := d.workflow(ctx, ev.Board)
	if err != nil {
		d.logf("workflow lookup failed", "board", ev.Board, "err", err)
		return
	}
	if st, ok := wf.Status(tsk.Status); ok && st.Role == model.RoleEnd {
		d.suppress(ctx, rule, ev.Board, task, tsk.Assignee, reasonRowTerminal)
		return
	}
	pr, _ := data["pr"].(string)
	if comment, err := d.notify(ctx, rule, ev.Board, task, tsk.Assignee,
		bodyFor(rule, task, tsk.Assignee, 0, pr), "", ""); err != nil {
		d.logErr(err)
		return
	} else if comment != nil {
		d.trackMention(ctx, ev.Board, task, tsk.Assignee, comment.ID)
	}
}

// onPRCheckFailed is R10 (docs/github-integration.md): a pr-fact
// event transitioned the task's PR check observation to failed → wake
// the task's assignee: the standing-bar run is red on the PR's head and
// the row will not merge until it is green. Wake, never auto-fix: the
// agent decides what the failure means (re-run, re-plan, or close).
// Suppressions match R8/R9: an UNASSIGNED row has no wake channel (the
// fact + event stay on the board), and a row in an END role has nothing
// left to attend to. One push per event, no cooldown: the event is a
// decision, not an aging signal, and the consume loop's cursor (advanced
// only after the event is applied) is the replay guard (the R7 pattern).
// Called under d.lock.
func (d *Dispatcher) onPRCheckFailed(ctx context.Context, ev model.Event, data map[string]any, check string) {
	task := ""
	if ev.Task != nil {
		task = *ev.Task
	}
	tsk, err := d.task(ctx, ev.Board, task)
	if err != nil {
		d.logf("task lookup failed", "board", ev.Board, "task", task, "err", err)
		return
	}
	if tsk.Assignee == "" {
		d.suppress(ctx, RulePRCheckFailed, ev.Board, task, "", reasonNoAssignee)
		return
	}
	wf, err := d.workflow(ctx, ev.Board)
	if err != nil {
		d.logf("workflow lookup failed", "board", ev.Board, "err", err)
		return
	}
	if st, ok := wf.Status(tsk.Status); ok && st.Role == model.RoleEnd {
		d.suppress(ctx, RulePRCheckFailed, ev.Board, task, tsk.Assignee, reasonRowTerminal)
		return
	}
	pr, _ := data["pr"].(string)
	detail := "the " + check + " check run on PR " + pr + "'s head"
	if comment, err := d.notify(ctx, RulePRCheckFailed, ev.Board, task, tsk.Assignee,
		bodyFor(RulePRCheckFailed, task, tsk.Assignee, 0, detail), "", ""); err != nil {
		d.logErr(err)
		return
	} else if comment != nil {
		d.trackMention(ctx, ev.Board, task, tsk.Assignee, comment.ID)
	}
}

// onReadyEntry is R4: a task entered ready → wake one idle agent.
// Selection (plan M7 §4.1, D0): capability routing when the task has
// labels and an idle agent's capabilities intersect them, else plain
// round-robin over all idle (M6 behavior). The route policy is recorded
// in the delivery log (route=capability / route=rr). This includes the
// blocker-release reflex (the board moves the unblocked task to ready
// with actor "board", reflex "board") — to the dispatcher, every entry
// into the ready role is the same event.
// Called under d.lock.
func (d *Dispatcher) onReadyEntry(ctx context.Context, board, task string, fromRole model.Role) {
	sctx := stateCtx(ctx)
	if fromRole == model.RoleReady {
		return
	}
	// The target set is THIS board's live agents (M11): a wake on
	// board A routes to board A's roster only — never across boards. An
	// agent alive elsewhere that has not touched this board in the window
	// is not in the set.
	agents, err := d.b.WhoBoard(ctx, board)
	if err != nil {
		d.logErr(err)
		return
	}
	var idle []string
	caps := make(map[string][]string, len(agents))
	for _, a := range agents {
		caps[a.Name] = a.Capabilities
		if !a.Alive || a.Name == Identity || a.HeldTask != nil {
			continue
		}
		idle = append(idle, a.Name)
	}
	sort.Strings(idle)
	if len(idle) == 0 {
		d.suppress(ctx, RuleWorkReady, board, task, "", reasonNoIdleAgent)
		return
	}
	// The task's labels are read fresh (the event carries only from/to).
	// A read failure degrades to plain rr — a wake must never be lost to
	// a lookup error. The task read is reused for the E1 wake below.
	var labels []string
	var tsk *model.Task
	if t, err := d.task(ctx, board, task); err != nil {
		d.logf("task lookup failed", "board", board, "task", task, "err", err)
	} else {
		tsk = t
		labels = t.Labels
	}
	candidates, route := candidatesFor(d.cfg.Routing, idle, labels, caps)
	// The pointer advances with the pick (not the outcome): a rate-capped
	// target has just been pushed for something else — spreading to the
	// next agent is the point of round-robin.
	idx, err := d.st.NextRR(sctx, board, len(candidates))
	if err != nil {
		d.logErr(err)
		return
	}
	target := candidates[idx]
	if ok, err := d.inCooldown(ctx, RuleWorkReady, board, task, target, d.cfg.CooldownReady); err != nil {
		d.logErr(err)
		return
	} else if ok {
		d.suppress(ctx, RuleWorkReady, board, task, target, reasonCooldown)
		return
	}
	// E1: the wake carries the briefing assembled from board state;
	// layer 1 keeps the template.
	wake := d.composeWake(ctx, board, task, target, tsk)
	comment, err := d.notify(ctx, RuleWorkReady, board, task, target,
		bodyFor(RuleWorkReady, task, target, 0, ""), wake, routeDetail(route))
	if err != nil {
		d.logErr(err)
		return
	}
	if comment != nil {
		d.trackMention(ctx, board, task, target, comment.ID)
	}
}

// trackMention puts a posted mention into the R5 pending table (first
// mention: attempts 0). A re-ping refreshes it with attempts+1 (fireR5).
func (d *Dispatcher) trackMention(ctx context.Context, board, task, agent string, commentID int64) {
	sctx := stateCtx(ctx)
	if err := d.st.UpsertPending(sctx, Pending{
		Board: board, Agent: agent, Task: task,
		CommentID: commentID, Ts: d.now(), Attempts: 0,
	}); err != nil {
		d.logErr(err)
	}
}

// ---- aging tick ------------------------------------------------------------------

// tick uses the GLOBAL roster on purpose (M11): the aging rules
// re-ping a NAMED agent (the reviewer, assignee, or mentioned agent of a
// specific board's row) — that is delivery to a known agent's channel, not
// routing to an arbitrary idle target. If the agent's process is running
// (globally alive), the push reaches it no matter which board it is
// currently touching; a per-board liveness here would suppress re-pings to
// an agent busy on another board and let a mention go unanswered. The
// cross-board refusal lives in onReadyEntry (R4), where the target is
// chosen: it reads WhoBoard.
func (d *Dispatcher) tick(ctx context.Context) {
	sctx := stateCtx(ctx)
	now := d.now()
	agents, err := d.b.Who(ctx)
	if err != nil {
		d.logErr(err)
		return
	}
	alive := map[string]bool{}
	for _, a := range agents {
		alive[a.Name] = a.Alive
	}

	boards, err := d.scopedBoards(ctx)
	if err != nil {
		d.logErr(err)
		return
	}
	// Delete-surface GC (plan M7 §4.6, D5): boards deleted since the last
	// tick leave per-board rows behind (rr pointer, review clocks, pending
	// mentions, triage idempotency). They are inert — every rule iterates
	// the boards just listed — but they leak, so prune them. Global-scope
	// dispatchers only: a fixed-scope dispatcher outliving its board is a
	// config error and keeps failing loudly on scopedBoards.
	if d.cfg.Board == "*" {
		keys := make([]string, 0, len(boards))
		for _, bd := range boards {
			keys = append(keys, bd.Key)
		}
		if err := d.st.PruneGoneBoards(sctx, keys); err != nil {
			d.logErr(err)
		}
	}
	for _, bd := range boards {
		wf, err := d.workflow(ctx, bd.Key)
		if err != nil {
			d.logErr(err)
			continue
		}
		rev, ok := wf.ByRole(model.RoleReview)
		if !ok {
			continue
		}
		page, err := d.b.ListTasks(ctx, bd.Key, model.TaskFilter{Status: rev.Key}, 0, 0)
		if err != nil {
			d.logErr(err)
			continue
		}
		for _, tsk := range page.Items {
			since, ok := d.st.ReviewSince(sctx, bd.Key, tsk.Key)
			if !ok {
				continue // entered review after the cursor was seeded; R1 owns it
			}
			age := now.Sub(since)
			if age < d.cfg.ReviewStale {
				continue
			}
			if alive[tsk.Reviewer] {
				d.fireR2(ctx, bd.Key, tsk, age)
			} else {
				d.fireR3(ctx, bd.Key, tsk, age, alive)
			}
		}
	}
	// R6 (plan M8 §5 D6): held claims inside the warning window get one
	// attention ping per claim (off by default; attention-only).
	if d.cfg.PreExpiry == PreExpiryOn {
		d.tickR6(ctx, boards, now)
	}
	d.fireR5(ctx, now)
}

// tickR6 scans every scoped board's claim status (the workflow's
// Claim.To — the only status a held claim can sit in) for claims inside
// the warning window (plan M8 §5 D6). Called under d.lock.
func (d *Dispatcher) tickR6(ctx context.Context, boards []model.Board, now time.Time) {
	for _, bd := range boards {
		wf, err := d.workflow(ctx, bd.Key)
		if err != nil {
			d.logErr(err)
			continue
		}
		if wf.Claim.To == "" {
			continue // no claim config: no held claims to warn
		}
		page, err := d.b.ListTasks(ctx, bd.Key, model.TaskFilter{Status: wf.Claim.To}, 0, 0)
		if err != nil {
			d.logErr(err)
			continue
		}
		for _, tsk := range page.Items {
			if tsk.Assignee == "" || tsk.ClaimExpiresAt == nil {
				continue
			}
			until := tsk.ClaimExpiresAt.Sub(now)
			if until <= 0 || until > d.cfg.PreExpiryWindow {
				continue
			}
			d.fireR6(ctx, bd.Key, tsk, until)
		}
	}
}

// fireR6 warns an assignee whose claim has entered the warning window
// (plan M8 §5 D6). Once per claim: the delivery log is the cooldown —
// the claim's claim_expires_at is pinned into the layer-1 delivery's
// detail (the notify extra) and read back with ClaimWarned, so a lapsed-
// then-reclaimed claim (new expiry) may be warned again while a second
// tick in the window is suppressed.
//
// Attention-only (locked decision 1): no version bump, no move, no
// re-claim — and by the refresh law (refresh requires the actor to BE the
// assignee) the dispatcher's own warning comment can never refresh the
// claim it warns about. It is deliberately not R5-tracked: the warning
// expects a re-claim, not a reply, and a re-ping would land minutes after
// the claim has already lapsed.
func (d *Dispatcher) fireR6(ctx context.Context, board string, tsk model.Task, until time.Duration) {
	sctx := stateCtx(ctx)
	assignee := tsk.Assignee
	marker := "claim=" + tsk.ClaimExpiresAt.UTC().Format(time.RFC3339Nano)
	warned, err := d.st.ClaimWarned(sctx, RulePreExpiry, board, tsk.Key, assignee, marker)
	if err != nil {
		d.logErr(err)
		return
	}
	if warned {
		d.suppress(ctx, RulePreExpiry, board, tsk.Key, assignee, reasonClaimWarned)
		return
	}
	if _, err := d.notify(ctx, RulePreExpiry, board, tsk.Key, assignee,
		bodyFor(RulePreExpiry, tsk.Key, assignee, until, ""), "", marker); err != nil {
		d.logErr(err)
	}
}

// fireR2 re-pings a reviewer who is alive but slow.
func (d *Dispatcher) fireR2(ctx context.Context, board string, tsk model.Task, age time.Duration) {
	reviewer := tsk.Reviewer
	if ok, err := d.inCooldown(ctx, RuleReviewStale, board, tsk.Key, reviewer, d.cfg.CooldownStale); err != nil {
		d.logErr(err)
		return
	} else if ok {
		d.suppress(ctx, RuleReviewStale, board, tsk.Key, reviewer, reasonCooldown)
		return
	}
	comment, err := d.notify(ctx, RuleReviewStale, board, tsk.Key, reviewer,
		bodyFor(RuleReviewStale, tsk.Key, reviewer, age, ""), "", "")
	if err != nil {
		d.logErr(err)
		return
	}
	if comment != nil {
		d.trackMention(ctx, board, tsk.Key, reviewer, comment.ID)
	}
}

// fireR3 escalates an orphaned review: the reviewer is dead, so every
// alive agent that is neither the reviewer nor the assignee is mentioned.
func (d *Dispatcher) fireR3(ctx context.Context, board string, tsk model.Task, age time.Duration, alive map[string]bool) {
	var targets []string
	for name := range alive {
		if !alive[name] || name == Identity || name == tsk.Reviewer || name == tsk.Assignee {
			continue
		}
		targets = append(targets, name)
	}
	sort.Strings(targets)
	if len(targets) == 0 {
		d.suppress(ctx, RuleReviewOrphaned, board, tsk.Key, "", reasonNoAgent)
		return
	}
	for _, target := range targets {
		if ok, err := d.inCooldown(ctx, RuleReviewOrphaned, board, tsk.Key, target, d.cfg.CooldownOrphaned); err != nil {
			d.logErr(err)
			continue
		} else if ok {
			d.suppress(ctx, RuleReviewOrphaned, board, tsk.Key, target, reasonCooldown)
			continue
		}
		comment, err := d.notify(ctx, RuleReviewOrphaned, board, tsk.Key, target,
			bodyFor(RuleReviewOrphaned, tsk.Key, target, age, ""), "", "")
		if err != nil {
			d.logErr(err)
			continue
		}
		if comment != nil {
			d.trackMention(ctx, board, tsk.Key, target, comment.ID)
		}
	}
}

// fireR5 walks the pending mentions: answered ones are cleared, stale
// ones are re-mentioned (bounded), exhausted ones stand unanswered.
func (d *Dispatcher) fireR5(ctx context.Context, now time.Time) {
	sctx := stateCtx(ctx)
	pendings, err := d.st.ListPending(sctx)
	if err != nil {
		d.logErr(err)
		return
	}
	for _, p := range pendings {
		age := now.Sub(p.Ts)
		if age < d.cfg.MentionStale {
			continue
		}
		if p.Attempts >= d.cfg.MaxRepings {
			if err := d.st.ClearPending(sctx, p.Board, p.Agent, p.Task); err != nil {
				d.logErr(err)
			}
			d.suppress(ctx, RuleMentionUnanswered, p.Board, p.Task, p.Agent, reasonMaxReached)
			continue
		}
		replied, err := d.hasReply(ctx, p)
		if err != nil {
			d.logErr(err)
			continue
		}
		if replied {
			if err := d.st.ClearPending(sctx, p.Board, p.Agent, p.Task); err != nil {
				d.logErr(err)
			}
			d.suppress(ctx, RuleMentionUnanswered, p.Board, p.Task, p.Agent, reasonAnswered)
			continue
		}
		comment, err := d.notify(ctx, RuleMentionUnanswered, p.Board, p.Task, p.Agent,
			bodyFor(RuleMentionUnanswered, p.Task, p.Agent, age, ""), "", "")
		if err != nil {
			// Layer 1 failed: keep the pending row (attempts unchanged) —
			// the next tick re-ages it and retries.
			continue
		}
		if comment == nil {
			// Suppressed (rate cap): the original mention stands; the
			// pending row keeps aging and is retried next tick.
			continue
		}
		// Re-ping posted: refresh the clock and bump the counter.
		if err := d.st.UpsertPending(sctx, Pending{
			Board: p.Board, Agent: p.Agent, Task: p.Task,
			CommentID: comment.ID, Ts: d.now(), Attempts: p.Attempts + 1,
		}); err != nil {
			d.logErr(err)
		}
	}
}

// hasReply reports whether the mentioned agent posted a comment on the
// task after the mention comment (comment ids are monotonic, so "after"
// is an id comparison — plan M6: "reply = comment by mentioned agent with
// greater comment id").
func (d *Dispatcher) hasReply(ctx context.Context, p Pending) (bool, error) {
	page, err := d.b.ListComments(ctx, p.Board, p.Task, 100, 0)
	if err != nil {
		return false, err
	}
	for _, c := range page.Items {
		if c.Author == p.Agent && c.ID > p.CommentID {
			return true, nil
		}
	}
	return false, nil
}

// ---- helpers ------------------------------------------------------------------

// stateCtx returns the context for local state commits: it outlives the
// run context (a clean shutdown must never abort a local commit a crash
// would complete atomically — the crash-safety law above) while keeping
// the run context's values. The run context bounds the transport calls
// (board reads, the long poll, channel delivery) only.
func stateCtx(ctx context.Context) context.Context {
	return context.WithoutCancel(ctx)
}

// task fetches one task (the REST face returns the bare task inside its
// TaskState wrapper).
func (d *Dispatcher) task(ctx context.Context, board, key string) (*model.Task, error) {
	// The read is the dispatcher's own: it names itself as the actor
	// (the read-seen watermark stamps server-side from the resolved
	// identity).
	st, err := d.b.GetTask(ctx, board, key, Identity)
	if err != nil {
		return nil, err
	}
	if st == nil || st.Task == nil {
		return nil, fmt.Errorf("task %s not found on board %s", key, board)
	}
	return st.Task, nil
}

// workflow returns the board's workflow, cached per process (invalidated
// on workflow-set events).
func (d *Dispatcher) workflow(ctx context.Context, board string) (model.Workflow, error) {
	if wf, ok := d.wfCache[board]; ok {
		return wf, nil
	}
	bd, err := d.b.GetBoard(ctx, board)
	if err != nil {
		return model.Workflow{}, err
	}
	if bd.Workflow == nil {
		return model.Workflow{}, fmt.Errorf("board %s: no workflow in response", board)
	}
	wf := *bd.Workflow
	d.wfCache[board] = wf
	return wf, nil
}

// logf / logErr — structured logging with the rule context.
func (d *Dispatcher) logf(msg string, kv ...any) {
	d.log.Info(msg, kv...)
}

func (d *Dispatcher) logErr(err error) {
	d.log.Error("state error", "err", err)
}
