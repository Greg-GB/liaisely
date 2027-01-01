// SPDX-License-Identifier: AGPL-3.0-only

// Package logic is the engine: the board's law. It owns workflow
// transitions, the claim contract, reflexes (dependency release, rollup,
// TTL reap), comments, mentions, stats, and export.
//
// Invariants it enforces (P2 — "the board is the law"):
//
//   - every mutation runs in ONE BEGIN IMMEDIATE transaction together with
//     its activity-log event and its reflexes — state and log can never
//     disagree
//   - the server clock is the only clock (TTL, liveness, aging)
//   - optimistic concurrency: every mutation bumps the task version
//   - the assignee invariant: only the assignee may move a claimed task
//   - the review gate: reviewer-set tasks may not jump active→end
//
// The engine is transport-agnostic: REST handlers, MCP tools, and the CLI
// all drive the same Core. Local mode (CLI on a file) and server mode
// (REST over the same Core) share every rule — no logic duplication.
package logic

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
	"github.com/Greg-GB/liaisely/internal/template"
)

// LivenessWindow: an agent is "alive" when it has touched the board within
// this window (server clock). 5 minutes covers both the Hermes cron period
// (5 min) and a thinking OpenCode turn with headroom.
const LivenessWindow = 5 * time.Minute

// DefaultStaleWindow: the aging reading (roster hygiene). A roster row
// with no touch for this long reads `stale` in who/roster — distinct from
// `dead` (the LivenessWindow reading: silent recently) — it is old, not
// just quiet. A board may set its own window (boards.stale_window,
// 0 = inherit this default); the global who uses the default (it has no
// board to read one from). No row is deleted for it: stale is a reading,
// the operator prunes.
const DefaultStaleWindow = 30 * 24 * time.Hour

// MaxEventBatch caps one long-poll batch (plan §21 limits).
const MaxEventBatch = 200

// ExportVersion is the version stamp of the export snapshot format (§18.1).
const ExportVersion = "1.1"

// Limits for task authoring (plan §21).
const (
	MaxTitleLen = 500
	MinPriority = 0
	MaxPriority = 5

	// DefaultPriority is the authoring default (medium).
	DefaultPriority = 2
)

// MaxInputLen is the byte cap on the free-text mutation inputs — the
// task description, the comment body, and the note (M13, LIA-318): one
// bound at the mutation entry, where every mutating call lands, so the
// DB, the FTS scan, the page render, and every export stop growing with
// an oversized payload. A byte cap (the cheap check): UTF-8 content
// counts by bytes, not runes.
const MaxInputLen = 64 * 1024

// checkInputLen is the shared free-text bound (M13, LIA-318, the
// per-board override LIA-339): a BAD_REQUEST naming the field, the
// title cap's shape. The bound lives in the engine, not a face —
// CLI, REST, and MCP all refuse the same payload with the same error.
// capBytes is the board's value (0 = inherit: the MaxInputLen default).
func checkInputLen(what, s string, capBytes int64) error {
	if capBytes <= 0 {
		capBytes = MaxInputLen
	}
	if int64(len(s)) > capBytes {
		return model.BadRequest(what + " exceeds " + strconv.FormatInt(capBytes, 10) + " bytes")
	}
	return nil
}

// inputCapBytes is the board's effective free-text byte cap (M13,
// LIA-339): the board's value when set, the LIA-318 default when it
// is not (0 = inherit, byte-for-byte). A missing board is a NOT_FOUND
// — the caller's first precondition either way.
func (c *Core) inputCapBytes(ctx context.Context, board string) (int64, error) {
	b, err := store.GetBoard(ctx, c.db, board)
	if err != nil {
		return 0, model.Internalf("load board %s: %v", board, err)
	}
	if b == nil {
		return 0, model.NotFound("board " + board)
	}
	return b.InputCap, nil
}

// inputCapBytesTx is inputCapBytes inside the caller's transaction: the
// batch face reads the cap in the batch transaction (a pool read while the
// batch holds the single write connection would wait forever).
func (c *Core) inputCapBytesTx(ctx context.Context, tx *sql.Tx, board string) (int64, error) {
	b, err := store.GetBoard(ctx, tx, board)
	if err != nil {
		return 0, model.Internalf("load board %s: %v", board, err)
	}
	if b == nil {
		return 0, model.NotFound("board " + board)
	}
	return b.InputCap, nil
}

// List pagination (§18.1): default 50, max 200 per page.
const (
	DefaultListLimit = 50
	MaxListLimit     = 200
)

// Clock is the only time source the engine trusts.
type Clock interface{ Now() time.Time }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now().UTC() }

// Observer receives post-commit metric hooks. Implementations must be
// goroutine-safe and non-blocking. Nil is valid (local CLI runs pass none).
//
// The actor is passed where it is known (plan M7 §4.3, D2) so the metric
// layer can label per-agent series: claims and transitions carry the
// acting agent (the system reaper acts as "board"), mentions carry the
// MENTIONED agent (the wake target, not the commenter).
type Observer interface {
	OnClaim(board, agent string)
	OnTransition(agent, from, to string)
	OnEvent(kind string)
	OnMention(agent string)
}

// EventRecord is the flat narrative of one committed activity-log entry:
// the single source (the events table) rendered for a consumer that wants
// the board's story, not its metrics. From/To are the status transition
// when the kind carries one; Note is the full note text (truncation, if
// any, is the consumer's concern — the engine never redacts history).
type EventRecord struct {
	Seq   int64
	Board string
	Task  string // task key; "" for board-level events
	Kind  string
	Actor string
	From  string
	To    string
	Note  string
	At    time.Time
}

// EventSink receives every activity-log entry AFTER the mutation that
// wrote it has committed — the durable source, never a pre-commit copy (a
// rolled-back mutation must leave no log line behind). Implementations
// must be goroutine-safe and non-blocking (a board mutation is never
// blocked or failed by telemetry). Nil is valid (local CLI runs pass
// none): with no sink the hook is a no-op.
type EventSink interface {
	OnEvent(r EventRecord)
}

// EventBus is the in-process publish channel behind the long-poll. It only
// says "something happened at/after seq N" — readers always re-read the DB
// (the durable source), so a restart loses no events (since replays).
type EventBus struct {
	mu   sync.Mutex
	cond *sync.Cond
	seq  int64
}

// NewEventBus builds a bus.
func NewEventBus() *EventBus {
	b := &EventBus{}
	b.cond = sync.NewCond(&b.mu)
	return b
}

// Publish announces that events up to seq are durable.
func (b *EventBus) Publish(seq int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if seq > b.seq {
		b.seq = seq
	}
	b.cond.Broadcast()
}

// Wait blocks until seq advances past since or ctx is done.
// Returns true when seq advanced, false when ctx fired first.
func (b *EventBus) Wait(ctx context.Context, since int64) bool {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
			return
		}
		b.mu.Lock()
		b.cond.Broadcast()
		b.mu.Unlock()
	}()
	defer close(done)
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.seq <= since {
		b.cond.Wait()
		if ctx.Err() != nil {
			return false
		}
	}
	return true
}

// bus is the wake seam behind the long-poll: production is EventBus;
// logic fixtures install a fake to drive bus contracts the real bus
// cannot produce (a wake after the context died — the per-pass
// deadline check defends against exactly that).
type bus interface {
	Publish(seq int64)
	Wait(ctx context.Context, since int64) bool
}

// channelRegistry is the held-channel registry (docs/dispatcher-engagement.md
// §1/§4, LIA-755): who is long-polling, as which agent identity, per
// board. In-process and ephemeral by law — it holds no durable state, and
// a server restart clears it (a restart means the connection is gone; the
// durable trace is the engagement events, not the registry).
//
// The reachability law (§4): a held long-poll AS an agent is the
// reachability proof. The delivery gate (engage.go) reads has: a target
// with a held channel is reached (the batch lands on its connection); a
// target with none is not-reached (a first-class event, never a silent
// drop). The touch-based reading (who, the dead-reviewer reflex) is
// untouched — this registry gates ROUTING only.
type channelRegistry struct {
	mu     sync.Mutex
	boards map[string]map[string]struct{}
}

func newChannelRegistry() *channelRegistry {
	return &channelRegistry{boards: make(map[string]map[string]struct{})}
}

// register records a held channel: board b is long-polled by agent a.
// An empty board (the global log) or an empty agent (no identity) records
// nothing — the registry is per-board and per-identity by law.
func (r *channelRegistry) register(board, agent string) {
	if board == "" || agent == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.boards[board] == nil {
		r.boards[board] = make(map[string]struct{})
	}
	r.boards[board][agent] = struct{}{}
}

// unregister clears a held channel (the connection closed). Idempotent:
// clearing an absent channel is a no-op.
func (r *channelRegistry) unregister(board, agent string) {
	if board == "" || agent == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if m := r.boards[board]; m != nil {
		delete(m, agent)
	}
}

// has reports whether agent holds a long-poll channel for board — the
// delivery gate's reachability proof.
func (r *channelRegistry) has(board, agent string) bool {
	if board == "" || agent == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.boards[board][agent]
	return ok
}

// wakeLimiter is the mass-flood guard (docs/dispatcher-engagement.md §12):
// a per-agent, per-window hard cap on DELIVERED wakes.
//
// Process-local (like rrCounter / channels / rejectLast) — a rate limit,
// not board state: a restart clears it, and the durable trace is the
// wake-limited event, not the counter. The cap is keyed by (board, agent):
// when an agent's delivered-wake count in the current window hits
// maxPerWin, further wakes in the window are suppressed (the delivery
// seam records wake-limited, not delivered). The work is never lost — the
// claim/pull path is independent of the wake, so capping the nudge never
// caps the work.
//
// The engine default is DISABLED (a zero cap and window: all wakes
// flow) — the engine is transport-agnostic and reads no env. The serve
// layer stamps the configured cap at startup (SetWakeLimit; the
// LIAISELY_WAKE_MAX / LIAISELY_WAKE_WINDOW env, docs/configuration.md),
// and a zero or negative window or cap on a stamped limiter disables the
// guard.
type wakeLimiter struct {
	mu        sync.Mutex
	window    time.Duration
	maxPerWin int
	counts    map[string]*wakeWindow // key: board + "|" + agent
}

type wakeWindow struct {
	count       int
	windowStart time.Time
}

func newWakeLimiter(window time.Duration, maxPerWin int) *wakeLimiter {
	return &wakeLimiter{
		window:    window,
		maxPerWin: maxPerWin,
		counts:    make(map[string]*wakeWindow),
	}
}

// allow reports whether a delivered wake for (board, agent) is within the
// current window's cap, and records it if so. It returns false when the
// cap is hit (the wake must be suppressed). A disabled limiter (a zero or
// negative window or cap) always allows.
func (l *wakeLimiter) allow(board, agent string, now time.Time) bool {
	if l == nil || l.maxPerWin <= 0 || l.window <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	key := board + "|" + agent
	w, ok := l.counts[key]
	if !ok || now.Sub(w.windowStart) >= l.window {
		w = &wakeWindow{windowStart: now}
		l.counts[key] = w
	}
	if w.count >= l.maxPerWin {
		return false
	}
	w.count++
	return true
}

// Core is the board engine bound to one SQLite store.
type Core struct {
	db    *store.DB
	clock Clock
	bus   bus
	obs   Observer
	// liveness — the LIA-464 probe (the process liveness law): wired
	// to the real probe in New (host gate + platform PID check);
	// nil in the fixtures that never register a host:pid (every
	// reading falls back to the touch-based law — fail-closed).
	// boardHost — the board's own host name (the probe's host gate);
	// "" when unresolvable (fail-closed: nothing is ever probed).
	liveness  LivenessProbe
	boardHost string
	sink      EventSink
	started   time.Time
	version   string

	// gateRun is the pre-end gate runner (M12, LIA-142): production is
	// realGateRunner (the real direct-exec); the logic fixtures install
	// a fake that drives pass/fail/timeout deterministically.
	gateRun GateRunner

	// rrCounter — the engagement decision's fallback-rung round-robin
	// pointer (engage.go, docs/dispatcher-engagement.md §3): process-local,
	// like the dispatcher's rr pointer — a fairness heuristic, not board
	// state (a restart resets it; the durable record is the
	// fallback-fired event, not the pointer).
	rrCounter atomic.Int64

	// channels — the held-channel registry (engage.go,
	// docs/dispatcher-engagement.md §1/§4, LIA-755): who is long-polling,
	// as which agent identity, per board. In-process and ephemeral by
	// law — a restart clears it (a restart means the connection is gone;
	// the durable trace is the events, not the registry). Set at the
	// long-poll seam (the REST route, the MCP face); read by the
	// delivery gate (hasChannel).
	channels *channelRegistry

	// wakeLimiter — the mass-flood guard (engage.go,
	// docs/dispatcher-engagement.md §12): a per-agent, per-window hard cap
	// on delivered wakes. Process-local (a restart clears it; the
	// durable trace is the wake-limited event). The engine default is
	// disabled (the engine reads no env); the serve layer stamps the
	// configured cap at startup (SetWakeLimit; the LIAISELY_WAKE_MAX /
	// LIAISELY_WAKE_WINDOW env, docs/configuration.md).
	wakeLimiter *wakeLimiter

	// cappedWakes — the redelivery queue (wake_redelivery.go, LIA-1005,
	// §12): the process-local FIFO of wakes the mass-flood guard held.
	// The cap shapes, it never drops: the queue drains on the event
	// stream's read cadence (withWakes) whenever the target's window
	// re-opens and it holds a channel again. Same honesty class as the
	// counter: process-local, and the wake-limited record is the
	// durable trace of a queued (or overflow-dropped) wake.
	cappedWakes *cappedWakeQueue

	// drainMu serializes the redelivery drain beat (wake_redelivery.go,
	// LIA-1005 review): the beat's peek → prechecks → allow() → popHead →
	// write spans several queue-mutex acquisitions, and every page
	// composition (withWakes) rides a beat on its own goroutine — so two
	// concurrent beats interleave on the same head: both peek it, both spend
	// the window, one pops the successor while its local wake is still the
	// head, and the head is double-delivered while the successor strands.
	// A process-wide TryLock makes the beat single-flight (the in-flight beat
	// drains the whole queue; a beat that finds one running adds nothing).
	drainMu sync.Mutex

	// autoMergeBaseFiles / autoMergeBaseLines — the startup resolution
	// of the diff bound (the serve config's LIAISELY_AUTO_MERGE_MAX_*
	// values, the documented constants when unset): the base of the
	// board > startup > constant precedence the routing's diff_over
	// condition resolves (R2) — the same precedence the gate reads,
	// so the two readers never disagree on the bound.
	autoMergeBaseFiles int
	autoMergeBaseLines int

	// templateResolve is the task-template resolver (M13, LIA-457):
	// production is template.Resolve (the operator dir, the per-board
	// dir, the built-ins); the logic fixtures may install a fake so a
	// create-spec with a template name is deterministic in tests.
	templateResolve func(board, name string) (*template.Template, error)

	// rejectMu guards rejectLast: the mutation-rejected event rate cap
	// (board|actor|task|code -> last write, reject.go).
	rejectMu   sync.Mutex
	rejectLast map[string]time.Time

	// lastReap is the reaper's last successful tick (unixnano; 0 =
	// never ticked — LIA-465, docs/engine-features.md: the health probe's
	// reaper check reads it; a process without a serve goroutine stays
	// 0 and reports "no tick yet" as ok).
	lastReap atomic.Int64

	// retentionDefault is the server's --retention flag (0 = off); the
	// board-level window (M13, LIA-338) overrides it per board, 0 on
	// the board inheriting the flag.
	retentionDefault time.Duration

	// mainRef is the deploy marker: the main SHA the deploy
	// step recorded (the LIAISELY_MAIN_REF env, baked at deploy). "" =
	// no marker (the probe's version-lag check reads "no marker set").
	// The server never learns main's SHA itself — the marker is set by
	// the deploy step (the LIAISELY_OTEL precedent: the board never
	// phones home).
	mainRef string
}

// New builds a Core over an open store.
func New(db *store.DB) *Core {
	return &Core{
		db:              db,
		clock:           realClock{},
		bus:             NewEventBus(),
		started:         time.Now().UTC(),
		version:         "0.0.0-dev",
		gateRun:         realGateRunner,
		templateResolve: template.Resolve,
		rejectLast:      map[string]time.Time{},
		liveness:        realLivenessProbe(defaultBoardHost()),
		boardHost:       defaultBoardHost(),
		channels:        newChannelRegistry(),
		wakeLimiter:     newWakeLimiter(0, 0), // disabled by default (the engine reads no env; the serve layer stamps the configured cap)
		cappedWakes:     newCappedWakeQueue(),
	}
}

// SetVersion stamps the binary version (reported by /healthz and stats).
func (c *Core) SetVersion(v string) { c.version = v }

// SetWakeLimit stamps the mass-flood guard (the per-agent, per-window
// cap on delivered wakes, docs/dispatcher-engagement.md §12). The serve
// layer calls it at startup with the LIAISELY_WAKE_MAX /
// LIAISELY_WAKE_WINDOW resolution (the tight 2 / 60s serve defaults;
// <= 0 disables the guard); tests call it to drive the limiter
// deterministically.
func (c *Core) SetWakeLimit(window time.Duration, maxPerWin int) {
	c.wakeLimiter = newWakeLimiter(window, maxPerWin)
}

// SetAutoMergeBaseBounds stamps the startup resolution of the
// auto-merge diff bound (the serve config's env values; 0 = the
// documented constants). The routing's diff_over condition resolves
// board override > this base (R2: the same precedence the gate reads).
func (c *Core) SetAutoMergeBaseBounds(files, lines int) {
	c.autoMergeBaseFiles = files
	c.autoMergeBaseLines = lines
}

// SetRetentionDefault stamps the server's --retention flag (the
// board-level window inherits it when 0) — LIA-465 health probe.
func (c *Core) SetRetentionDefault(d time.Duration) { c.retentionDefault = d }

// SetMainRef stamps the deploy marker: the main SHA the
// deploy step recorded. The health probe's version-lag check compares
// the binary's build commit against it — a stale deploy reads degraded
// on the board's own health surface.
func (c *Core) SetMainRef(s string) { c.mainRef = s }

// SetClock swaps in a fake clock (tests only).
func (c *Core) SetClock(cl Clock) { c.clock = cl }

// SetObserver installs the metric observer (server mode only).
func (c *Core) SetObserver(o Observer) { c.obs = o }

// SetEventSink installs the post-commit activity-log sink (server mode
// only, e.g. the OTLP event stream); nil is the default.
func (c *Core) SetEventSink(s EventSink) { c.sink = s }

// SetGateRunner swaps the pre-end gate runner (tests only): a fake that
// drives pass/fail/timeout deterministically, no real children.
func (c *Core) SetGateRunner(r GateRunner) { c.gateRun = r }

// DB exposes the underlying store (health probe, metrics).
func (c *Core) DB() *store.DB { return c.db }

// Bus exposes the event bus (the REST long-poll layer).
func (c *Core) Bus() bus { return c.bus }

// RegisterChannel records a held long-poll channel: agent is long-polling
// board (the set seam, docs/dispatcher-engagement.md §1/§4, LIA-755). The
// long-poll route and the MCP event_wait face call it when a connection
// with an agent identity opens. An empty board (global log) or identity
// records nothing. Idempotent: re-registering is a no-op.
func (c *Core) RegisterChannel(board, agent string) {
	if c.channels != nil {
		c.channels.register(board, agent)
	}
}

// UnregisterChannel clears a held long-poll channel (the connection
// closed). Idempotent.
func (c *Core) UnregisterChannel(board, agent string) {
	if c.channels != nil {
		c.channels.unregister(board, agent)
	}
}

// HasChannel reports whether agent holds a long-poll channel for board —
// the delivery gate's reachability proof (the routing gate reads this).
func (c *Core) HasChannel(board, agent string) bool {
	if c.channels == nil {
		return false
	}
	return c.channels.has(board, agent)
}

// UptimeS is the process age in seconds (health, stats).
func (c *Core) UptimeS() int64 { return int64(time.Since(c.started).Seconds()) }

// ---- conversion -----------------------------------------------------------

// taskToModel converts a row to the wire task. q is the Queryer the
// resolution may use: INSIDE a write transaction pass the tx itself — the
// pool is single-connection, so a pool-side query while the tx holds the
// connection is a self-deadlock.
func (c *Core) taskToModel(ctx context.Context, q store.Queryer, t *store.TaskRow) (*model.Task, error) {
	out := &model.Task{
		ID:              t.ID,
		Key:             t.Key,
		Board:           t.Board,
		Title:           t.Title,
		Description:     t.Description,
		Status:          t.Status,
		Priority:        t.Priority,
		Assignee:        t.Assignee,
		Reviewer:        t.Reviewer,
		Labels:          t.Labels,
		Artifacts:       t.Artifacts,
		Paths:           t.Paths,
		Due:             t.Due,
		Ordered:         t.Ordered,
		BlockedBy:       t.BlockedBy,
		BlockedStatus:   t.BlockedStatus,
		BlockedReason:   t.BlockedReason,
		AttentionReason: t.AttentionReason,
		AttentionSince:  t.AttentionSince,
		ClaimExpiresAt:  t.ClaimExpiresAt,
		LastGateRefusal: t.LastGateRefusal,
		Cost:            t.Cost,
		Evidence:        t.Evidence,
		Risk:            t.Risk,
		Steps:           t.Steps,
		WorkingMemory:   t.WorkingMemory,
		CreatedBy:       t.CreatedBy,
		UpdatedBy:       t.UpdatedBy,
		A2AID:           t.A2AID,
		CreatedAt:       t.CreatedAt,
		UpdatedAt:       t.UpdatedAt,
		Version:         t.Version,
	}
	if t.RecurrenceJSON != nil {
		var r model.Recurrence
		if err := json.Unmarshal([]byte(*t.RecurrenceJSON), &r); err == nil {
			out.Recurrence = &r
			out.RecurrenceRuns = &t.RecurrenceRuns
			out.RecurrenceNextDue = t.RecurrenceNextDue
		}
	}
	if t.ScheduledWakeJSON != nil {
		var w model.ScheduledWake
		if err := json.Unmarshal([]byte(*t.ScheduledWakeJSON), &w); err == nil {
			out.ScheduledWake = &w
			out.ScheduledWakeRuns = &t.ScheduledWakeRuns
			out.ScheduledWakeNextDue = t.ScheduledWakeNextDue
			out.ScheduledWakeLastFired = t.ScheduledWakeLastFired
		}
	}
	// The review-decision record (the review-rules rollout, R1;
	// LIA-724): nil column = no decision recorded (the pre-routing
	// world). A non-nil empty value cannot occur — the write path
	// stores NULL on a clear.
	if t.ReviewDecisionJSON != nil && *t.ReviewDecisionJSON != "" {
		var d model.ReviewDecision
		if err := json.Unmarshal([]byte(*t.ReviewDecisionJSON), &d); err == nil {
			out.ReviewDecision = &d
		}
	}
	if t.ParentID != nil {
		if k, err := store.TaskKeyByID(ctx, q, *t.ParentID); err == nil {
			out.Parent = &k
		}
	}
	if t.AwaitingMergeSince != nil {
		// Awaiting-merge representation (M12, LIA-218,
		// docs/llm-surfaces.md §5): the claim is exempt from its TTL,
		// so its expiry renders null — the stored value stands for the
		// moment the exemption ends and is not shown. The mark carries
		// when the exemption began.
		out.ClaimExpiresAt = nil
		out.AwaitingMergeSince = t.AwaitingMergeSince
	}
	return out, nil
}

func boardToModel(b *store.BoardRow) (*model.Board, error) {
	var wf model.Workflow
	if err := json.Unmarshal([]byte(b.WorkflowJSON), &wf); err != nil {
		return nil, model.Internalf("board %s workflow: %v", b.Key, err)
	}
	return &model.Board{
		Key:               b.Key,
		Name:              b.Name,
		KeyPrefix:         b.KeyPrefix,
		Workflow:          &wf,
		CreatedAt:         b.CreatedAt,
		InputCap:          b.InputCap,
		Retention:         b.Retention,
		Recurrence:        b.Recurrence,
		AutoMergeMaxFiles: b.AutoMergeMaxFiles,
		AutoMergeMaxLines: b.AutoMergeMaxLines,
		StaleWindow:       b.StaleWindow,
		GitHubRepo:        b.GitHubRepo,
	}, nil
}

// boardAndWorkflow loads a board row + parsed workflow (NotFound when absent).
func (c *Core) boardAndWorkflow(ctx context.Context, q store.Queryer, key string) (*store.BoardRow, *model.Workflow, error) {
	b, err := store.GetBoard(ctx, q, key)
	if err != nil {
		return nil, nil, model.Internalf("load board %s: %v", key, err)
	}
	if b == nil {
		return nil, nil, model.NotFound("board " + key)
	}
	var wf model.Workflow
	if err := json.Unmarshal([]byte(b.WorkflowJSON), &wf); err != nil {
		return nil, nil, model.Internalf("board %s workflow: %v", key, err)
	}
	return b, &wf, nil
}

// boardExists reports whether any board exists (local-mode init hint).
func (c *Core) boardExists(ctx context.Context) bool {
	n, err := store.CountBoards(ctx, c.db)
	return err == nil && n > 0
}

// publishAfterCommit publishes a batch of seqs to the long-poll bus and,
// when a sink is installed, delivers each committed event to it. The
// record is read back from the durable source (the row was committed in
// this process moments ago): a rolled-back mutation leaves no seq here,
// so the sink never sees a phantom. A read-back failure (unreachable in
// practice — same DB, same process) skips the sink for that row: the
// board state is already committed, telemetry must not shadow it.
//
// It is also the engagement decision's seam (engage.go): each committed
// event runs the law, and the law's consequences — the fallback-fired
// record (the fallback rung's pick) and the delivery outcome (the
// delivered ack or the not-reached event, for every named target) —
// are committed beside it. The records are published after the
// triggers (in increasing seq order), so a woken long-poll reader
// re-snapshots to the full committed state: the records land with
// their trigger, not after the wake.
func (c *Core) publishAfterCommit(ctx context.Context, seqs []int64) {
	var extra []int64
	for _, s := range seqs {
		c.sinkEvent(ctx, s)
		extra = append(extra, c.engage(ctx, s)...)
	}
	for _, s := range seqs {
		c.bus.Publish(s)
	}
	for _, s := range extra {
		c.bus.Publish(s)
	}
}

// sinkEvent builds the narrative record for one committed event and hands
// it to the sink (no-op when none is installed).
func (c *Core) sinkEvent(ctx context.Context, seq int64) {
	if c.sink == nil {
		return
	}
	e, err := store.GetEventBySeq(ctx, c.db, seq)
	if err != nil || e == nil {
		return
	}
	r := EventRecord{Seq: e.Seq, Board: e.Board, Kind: e.Kind, Actor: e.Actor, At: e.At}
	if e.TaskID != nil {
		if k, err := store.TaskKeyByID(ctx, c.db, *e.TaskID); err == nil {
			r.Task = k
		}
	}
	if data, err := e.Data(); err == nil {
		if m, ok := data.(map[string]any); ok {
			r.From, _ = m["from"].(string)
			r.To, _ = m["to"].(string)
			r.Note, _ = m["note"].(string)
		}
	}
	c.sink.OnEvent(r)
}

// isOperatorActor reports whether the named actor carries the operator
// principal kind (LIA-282) — the human authority token. A missing row or
// a read failure is agent-class: the bypass law is fail-closed (an
// unknown caller gets the full engine law). q is the in-transaction
// Queryer the caller already holds.
func (c *Core) isOperatorActor(ctx context.Context, q store.Queryer, actor string) bool {
	if actor == "" {
		return false
	}
	kind, err := store.AgentKind(ctx, q, actor)
	if err != nil {
		return false
	}
	return kind == string(model.AgentKindOperator)
}

// versionConflict is the ifVersion check for write paths that run
// reapClaimsTx inside their own transaction (LIA-527). preVersion is the
// target row's version captured BEFORE the reap in the same transaction:
// the write's own awaiting-merge sync pass can set or clear the row's
// mark and bump its version in-transaction, and a write must not conflict
// against its own side effect — it is validated against the state the
// caller could have observed (pre-reap), and the side effect rides on top
// of the validated write. When the reap did not touch the row,
// preVersion == version and the check is byte-for-byte the plain one.
// The laws that follow the check still see the post-reap row, so an
// in-transaction claim reap still fails the assignee laws as before.
func versionConflict(key string, ifVersion *int, preVersion, version int) error {
	if ifVersion == nil || *ifVersion == version || *ifVersion == preVersion {
		return nil
	}
	return model.Keyf(model.CodeVersionConflict,
		"task changed (version "+strconv.Itoa(version)+", got "+strconv.Itoa(*ifVersion)+"); re-read and retry", key)
}

// isAccountActor reports whether the named actor is a registered account
// (M12 #3, LIA-153, the mode B owner principal). Fail-closed like the
// operator law: a read failure is not account-class. An account takes
// no part in liveness (the liveness-skip law) and, when it creates a
// board, the board is owned by it (the per-board membership law). It is
// NOT board-wide authority: the operator bypass above reads the agents
// table, which never carries an account row.
func (c *Core) isAccountActor(ctx context.Context, q store.Queryer, actor string) bool {
	return store.IsAccount(ctx, q, actor)
}

// touchAgentTx registers the actor in the roster and refreshes its
// last_seen (P4 liveness). Called inside every mutating transaction: in
// local mode the engine is the only traffic, so it owns the roster.
// (Server mode additionally upserts on every authenticated request, which
// is idempotent with this.) It also stamps the per-board touch
// (board_agents, M11, LIA-129) — the board-scoped roster reads it.
// Operators (LIA-282) and accounts (M12 #3, LIA-153) take no part in
// liveness: the roster is the worker surface, and an authority act must
// not make an operator "alive" (or wake-eligible) — they are excluded
// from who by kind anyway; an account has no agents-table row at all.
//
// LIA-464: the request's own host:pid registration rides the same
// upsert (the context the transport layer set from the
// X-Liaisely-Host / X-Liaisely-PID headers): the mutation path and the
// TouchAgent request path register identically, so either keeps the
// registration current.
func (c *Core) touchAgentTx(ctx context.Context, tx *sql.Tx, board, actor string, now time.Time) error {
	if actor == "" || actor == boardActor {
		return nil // the board is not an agent
	}
	if c.isOperatorActor(ctx, tx, actor) || c.isAccountActor(ctx, tx, actor) {
		// LIA-282 / LIA-153: authority and account principals are
		// excluded from the worker roster (see the function comment).
		return nil
	}
	host, pid := ClientLiveness(ctx)
	if err := store.UpsertAgent(ctx, tx, actor, host, pid, now); err != nil {
		// The name-shape law (roster hygiene): a malformed name is a
		// client bug — a BAD_REQUEST naming the name, not an internal
		// error (the row is refused, the transaction rolls back).
		if errors.Is(err, store.ErrBadAgentName) {
			return model.New(model.CodeBadRequest, err.Error())
		}
		return model.Internalf("roster upsert %s: %v", actor, err)
	}
	if err := store.TouchAgentBoard(ctx, tx, board, actor, now); err != nil {
		return model.Internalf("board roster upsert %s/%s: %v", board, actor, err)
	}
	return nil
}

// appendEventTx writes one activity-log row inside the caller's
// transaction and returns its global seq.
func (c *Core) appendEventTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow, taskID int64, kind, actor string, data any, now time.Time) (int64, error) {
	seq, err := store.AppendEvent(ctx, tx, b.Key, &taskID, kind, actor, dataJSON(data), now)
	if err != nil {
		return 0, model.Internalf("append %s event: %v", kind, err)
	}
	return seq, nil
}

// dataJSON renders an event payload (always an object).
func dataJSON(v any) string {
	if v == nil {
		return "{}"
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// ---- board operations -----------------------------------------------------

// CreateBoard registers a board (spec is model.BoardSpec). The workflow
// must validate; defaults: key ← name, prefix ← "LIA".
func (c *Core) CreateBoard(ctx context.Context, spec model.BoardSpec, actor string) (*model.Board, error) {
	if spec.Key == "" {
		return nil, model.BadRequest("board key required")
	}
	if spec.Name == "" {
		spec.Name = spec.Key
	}
	if spec.Prefix == "" {
		spec.Prefix = "LIA"
	}
	if err := model.ValidateWorkflow(&spec.Workflow); err != nil {
		return nil, err
	}
	// The per-board input cap (M13, LIA-339): 0 = inherit the engine
	// default (byte-for-byte today); a positive byte count is the
	// board's own bound. Negative is a client error (the engine never
	// stores a value the bound check cannot use).
	if spec.InputCap < 0 {
		return nil, model.BadRequest("input_cap must be 0 (inherit) or a positive byte count")
	}
	// The per-board event retention window (M13, LIA-338): 0 = inherit
	// the server's --retention flag (byte-for-byte today); a positive
	// second count is the board's own window. Negative is a client error
	// (the engine never stores a value the pass cannot use).
	if spec.Retention < 0 {
		return nil, model.BadRequest("retention must be 0 (inherit) or a positive second count")
	}
	// The board-level auto-merge bounds (M13, LIA-577): 0 = inherit the
	// startup env resolution (byte-for-byte today); positive = the
	// board's own live bound. Negative is a client error (the engine
	// never stores a value the gate cannot use).
	if spec.AutoMergeMaxFiles < 0 || spec.AutoMergeMaxLines < 0 {
		return nil, model.BadRequest("automerge bounds must be 0 (inherit) or a positive count")
	}
	now := c.clock.Now()
	wfJSON, err := json.Marshal(spec.Workflow)
	if err != nil {
		return nil, model.Internalf("encode workflow: %v", err)
	}
	var seqs []int64
	err = store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		// The creator's per-board touch stamps the board being created:
		// on success the creator is its first member (the row rolls back
		// with the tx if the create is refused).
		if err := c.touchAgentTx(ctx, tx, spec.Key, actor, now); err != nil {
			return err
		}
		if _, err := store.CreateBoard(ctx, tx, spec.Key, spec.Name, spec.Prefix, string(wfJSON), spec.InputCap, spec.Retention, spec.Recurrence, spec.AutoMergeMaxFiles, spec.AutoMergeMaxLines, now); err != nil {
			if strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "constraint") {
				return model.Keyf(model.CodeBadRequest, "board key already exists: "+spec.Key, spec.Key)
			}
			return model.Internalf("create board: %v", err)
		}
		s, err := store.AppendEvent(ctx, tx, spec.Key, nil, string(model.EventBoardCreated), actor,
			dataJSON(map[string]any{"name": spec.Name}), now)
		if err != nil {
			return err
		}
		seqs = append(seqs, s)
		// Mode B per-board membership (M12 #3, LIA-153): a board
		// created by an account is owned by it — which account creates
		// which board, and thereby which agent tokens it issues (the
		// token routes' per-board ACL). Any other actor (shared token,
		// agent, operator, local mode) creates an unowned board: mode A,
		// byte-for-byte.
		if c.isAccountActor(ctx, tx, actor) {
			if err := store.SetBoardOwner(ctx, tx, spec.Key, actor, now); err != nil {
				return err
			}
			s2, err := store.AppendEvent(ctx, tx, spec.Key, nil, string(model.EventBoardOwned), actor,
				dataJSON(map[string]any{"owner": actor}), now)
			if err != nil {
				return err
			}
			seqs = append(seqs, s2)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	if c.obs != nil {
		c.obs.OnEvent(string(model.EventBoardCreated))
	}
	return c.GetBoard(ctx, spec.Key)
}

// GetBoard loads a board including its workflow.
func (c *Core) GetBoard(ctx context.Context, key string) (*model.Board, error) {
	b, wf, err := c.boardAndWorkflow(ctx, c.db, key)
	if err != nil {
		return nil, err
	}
	m, err := boardToModel(b)
	if err != nil {
		return nil, err
	}
	m.Workflow = wf
	// Mode B (M12 #3, LIA-153): the per-board ownership, "" for a mode
	// A board (the field is omitted from the JSON in that case).
	if m.Owner, err = store.BoardOwner(ctx, c.db, key); err != nil {
		return nil, model.Internalf("board owner %s: %v", key, err)
	}
	// The membership (LIA-446): nil for a mode A board (omitted from
	// the JSON — byte-for-byte the pre-tiers shape).
	if m.Members, err = c.boardMembers(ctx, key); err != nil {
		return nil, err
	}
	return m, nil
}

// boardMembers loads the board's memberships (LIA-446) into the model
// (sorted by name; nil for a mode A board).
func (c *Core) boardMembers(ctx context.Context, key string) ([]model.BoardMember, error) {
	rows, err := store.BoardMembers(ctx, c.db, key)
	if err != nil {
		return nil, model.Internalf("board members %s: %v", key, err)
	}
	out := make([]model.BoardMember, 0, len(rows))
	for _, r := range rows {
		out = append(out, model.BoardMember{Name: r.Member, Role: r.Role})
	}
	return out, nil
}

// ListBoards returns all boards (with workflows).
func (c *Core) ListBoards(ctx context.Context) ([]model.Board, error) {
	rows, err := store.ListBoards(ctx, c.db)
	if err != nil {
		return nil, model.Internalf("list boards: %v", err)
	}
	out := make([]model.Board, 0, len(rows))
	for _, r := range rows {
		m, err := boardToModel(r)
		if err != nil {
			return nil, err
		}
		// Mode B (M12 #3, LIA-153): the per-board ownership, "" for a
		// mode A board (omitted from the JSON in that case).
		if m.Owner, err = store.BoardOwner(ctx, c.db, r.Key); err != nil {
			return nil, model.Internalf("board owner %s: %v", r.Key, err)
		}
		// The membership (LIA-446): nil for a mode A board (omitted).
		if m.Members, err = c.boardMembers(ctx, r.Key); err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, nil
}

// SetWorkflow replaces a board's workflow, subject to the change-safety
// rules: new statuses may be ADDED, flags may change, but any status a task
// currently sits in must survive with the same role.
//
// caller is the caller class (M12, LIA-142, docs/engine-law.md
// §4): the gate field is operator-class-only — any gate difference
// (add, change, or clear) from an agent-class caller is refused with
// FORBIDDEN before any write, and no event is written; an agent-class
// edit of a NON-gate field is unaffected.
func (c *Core) SetWorkflow(ctx context.Context, key string, next model.Workflow, actor string, caller model.CallerClass) (*model.Board, error) {
	now := c.clock.Now()
	var seqs []int64
	reviewChanged := false
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, wf, err := c.boardAndWorkflow(ctx, tx, key)
		if err != nil {
			return err
		}
		// The gate law (operator-class-only, §4): check before any
		// write — a refused edit leaves no trace but the refusal.
		changes := gateDiff(wf, &next)
		if caller == model.CallerAgent && len(changes) > 0 {
			return model.New(model.CodeForbidden, "the gate field of the workflow is operator-only (set it from the operator surface, e.g. the local CLI)")
		}
		// The auto-merge proof mode is a gate decision too (M13,
		// LIA-368): the proof the merge gate requires is the owner's
		// call — agent-class edits that change it are refused, same
		// law as the gate field, same no-trace behavior.
		if caller == model.CallerAgent && !autoMergeConfsEqual(wf.AutoMerge, next.AutoMerge) {
			return model.New(model.CodeForbidden, "the auto_merge proof field of the workflow is operator-only (the auto-merge gate's proof mode is a gate decision — set it from the operator surface, e.g. the local CLI)")
		}
		// The review routing and the sensitive-path list are gate
		// decisions too (R2, LIA-725): the table that computes each
		// row's review class, and the list the routing and the
		// auto-merge gate both read (one list, two readers) — the
		// owner's call, same law as the gate field and auto_merge.
		// gated_by is excluded from the diff (its write law predates
		// R2 and is unchanged).
		if caller == model.CallerAgent && !model.ReviewConfsEqual(wf.Review, next.Review) {
			return model.New(model.CodeForbidden, "the review routing and sensitive-paths fields of the workflow are operator-only (they decide which rows are review-gated and what is sensitive — set them from the operator surface, e.g. the local CLI)")
		}
		reviewChanged = !model.ReviewConfsEqual(wf.Review, next.Review)
		if err := c.touchAgentTx(ctx, tx, key, actor, now); err != nil {
			return err
		}
		// in-use statuses: distinct status keys of the board's tasks.
		rows, err := tx.QueryContext(ctx, "SELECT DISTINCT status FROM tasks WHERE board = ?", b.Key)
		if err != nil {
			return model.Internalf("distinct statuses: %v", err)
		}
		defer rows.Close()
		inUse := map[string]model.Role{}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				return model.Internalf("scan status: %v", err)
			}
			if st, ok := wf.Status(s); ok {
				inUse[s] = st.Role
			}
		}
		if err := rows.Err(); err != nil {
			return model.Internalf("scan statuses: %v", err)
		}
		rows.Close()
		if err := model.ValidateWorkflowChange(wf, &next, inUse); err != nil {
			return err
		}
		wfJSON, err := json.Marshal(next)
		if err != nil {
			return model.Internalf("encode workflow: %v", err)
		}
		if err := store.SetBoardWorkflow(ctx, tx, key, string(wfJSON)); err != nil {
			return model.Internalf("set workflow: %v", err)
		}
		// The workflow-set event: the gate law's audit payload
		// (docs/engine-law.md §4) — gate_changed carries one
		// {status, from, to} per changed gate, the null side on
		// add/remove, from/to the full GateConf. No gate change → the
		// historical empty data.
		var data any
		if len(changes) > 0 {
			gc := make([]map[string]any, 0, len(changes))
			for _, ch := range changes {
				gc = append(gc, map[string]any{"status": ch.Status, "from": ch.From, "to": ch.To})
			}
			data = map[string]any{"gate_changed": gc}
		}
		s, err := store.AppendEvent(ctx, tx, key, nil, string(model.EventWorkflowSet), actor, dataJSON(data), now)
		if err != nil {
			return err
		}
		seqs = append(seqs, s)
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.publishAfterCommit(ctx, seqs)
	if c.obs != nil {
		c.obs.OnEvent(string(model.EventWorkflowSet))
	}
	// A routing or sensitive-paths change re-derives every
	// non-terminal row's decision (R2): the churn is real — it is a
	// decision change; the no-churn law keeps the rows whose answer
	// did not move silent. A refusal leaves no trace but itself.
	if reviewChanged {
		if err := c.reevaluateBoardRouting(ctx, key, "routing-change"); err != nil {
			return nil, err
		}
	}
	return c.GetBoard(ctx, key)
}
