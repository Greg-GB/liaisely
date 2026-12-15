// SPDX-License-Identifier: AGPL-3.0-only

// engage.go — the engagement decision (docs/dispatcher-engagement.md §3,
// Ch 2): which event wakes which agent.
//
// The law is a pure function of (event, row, roles, roster). The five
// rules name the wake target from the row's own fields (no profiling —
// the board never ranks agents by capability), and a claimed event with
// no named target takes the fallback rung — the dispatcher's R4
// candidate pick, preserved in-bar: the board's live agents,
// capability-intersected when the row carries labels, selected by the
// caller's round-robin counter.
//
// The seam (publishAfterCommit) is the invocation: each committed event
// runs the law, and its writable consequences land in the durable log
// beside the event that triggered it. The delivery outcome (Ch 1+3,
// LIA-755) is the record for every engagement — the target (named or
// fallback-picked) with a held channel writes the delivered ack, and
// without one writes the not-reached event (the routing gate, never a
// silent drop). The fallback rung additionally writes the fallback-fired
// record (the board's candidate pick). An event kind the law does not
// claim is not an engagement: no target, no rung, never a guess.
package logic

import (
	"context"
	"database/sql"
	"sort"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// Rung is the decision's answer to "which agent, by what rule".
type Rung string

const (
	// RungNone — the kind is not claimed: not an engagement.
	RungNone Rung = ""
	// RungClaim — rule 1: a claim / move of a row → its assignee.
	RungClaim Rung = "rule-1"
	// RungReview — rule 2: a move into the review role → the named
	// reviewer.
	RungReview Rung = "rule-2"
	// RungMention — rule 3: a mention on a comment → the named agent.
	RungMention Rung = "rule-3"
	// RungTerminal — rule 4: a terminal fact on a row (a move into an
	// end role, a merged PR) → its holder (the assignee).
	RungTerminal Rung = "rule-4"
	// RungVerdict — rule 5: a verdict on the row's PR fact → its author.
	RungVerdict Rung = "rule-5"
	// RungFallback — no named target: the candidate pick (R4).
	RungFallback Rung = "fallback"
)

// Route is the fallback rung's policy name — the audit fragment R4
// records ("which policy picked is auditable"). The dispatcher keeps the
// same values behind the dispatch tag, so the two readings agree.
const (
	RouteRR         = "rr"
	RouteCapability = "capability"
)

// Decision is the law's answer for one committed event.
type Decision struct {
	// Target — the agent the decision names. "" when nothing is named:
	// the fallback rung (the caller picks from Candidates), or no
	// engagement at all (RungNone).
	Target string
	// Rung — the rule that named the target (RungNone when the kind is
	// not claimed; RungFallback when no field named an agent).
	Rung Rung
	// Candidates — the fallback rung's target set (the roster's live
	// agents, capability-filtered per R4), sorted by name. Populated
	// only when Rung is RungFallback.
	Candidates []string
	// Route — the fallback's route policy (RouteRR | RouteCapability);
	// "" except on the fallback rung.
	Route string
}

// Decide is the engagement decision — a pure function of the committed
// event, the row it touches (nil when the event is board-level, or the
// row is gone), the board workflow's role map (status key → role), and
// the board's roster (the fallback rung's target set, with liveness and
// capabilities).
//
// The five rules (docs/dispatcher-engagement.md §3), total over the kinds
// they claim:
//
//	rule 1  a claim / move of a row          → its assignee
//	rule 2  a move into the review role      → the named reviewer
//	rule 3  a mention on a comment           → the named agent
//	rule 4  a terminal fact (a move into an
//	        end role, a merged PR)            → its holder (the assignee)
//	rule 5  a verdict on the row's PR fact   → its author (created_by)
//
// A claimed kind with an empty named field takes the fallback rung: the
// dispatcher's candidate pick (R4) over the roster's live agents —
// EXCEPT a claim-expired, the drip law: a lapse is a passive return to
// the pool, not a call to action, so an unassigned row after a lapse
// names no rung (RungNone) and takes no fallback. Only a claim-expired
// that still carries a named assignee (unusual; a lapse clears the
// claim) names it. The rationale: a burst of lapses (a parked agent's
// claims expiring one after another) would otherwise fire a fallback
// wake each, and the woken agent re-claiming re-arms the next lapse —
// the claim→expire→wake→re-claim loop. A pr-fact that is neither a
// merge nor a verdict (open, closed), and every kind the table does not
// list, is not claimed: RungNone, no candidates, never a guess.
//
// The self-wake suppression: an event's actor has just acted, so it is
// awake by definition — and a wake moves an IDLE agent into work. A
// named target that is the actor is therefore not an engagement: a
// claim self-wakes (the claimer is the new assignee), and the
// assignee closing their own row is the same shape. The
// move-to-a-different-agent case is the work rule 1 serves.
func Decide(e model.Event, row *model.Task, roles map[string]model.Role, roster []model.Agent) Decision {
	var (
		rung  Rung
		named string
	)
	switch e.Kind {
	case model.EventClaimed:
		rung, named = RungClaim, assigneeOf(row)
	case model.EventClaimExpired:
		// The drip law (the claim-expired exception to the fallback): a
		// lapse is a passive return to the pool, not a call to action.
		// An unassigned row after a lapse names no rung (RungNone) — no
		// fallback pick, no wake. Only a claim-expired that still carries
		// a named assignee (unusual; a lapse clears the claim) names it.
		// Rationale: a burst of lapses (a parked agent's claims expiring
		// one after another) would otherwise fire a fallback wake each,
		// and the woken agent re-claiming re-arms the next lapse — the
		// claim→expire→wake→re-claim loop. A genuine work signal (a move
		// to the pool, a mention, a PR fact) still takes the fallback.
		// (The named is the OUTER one — a := local here would leave the
		// outer empty and fall through to the fallback.)
		named = assigneeOf(row)
		if named == "" {
			return Decision{}
		}
		rung = RungClaim
	case model.EventTaskMoved:
		switch roles[eventString(e, "to")] {
		case model.RoleReview:
			rung, named = RungReview, reviewerOf(row)
		case model.RoleEnd:
			rung, named = RungTerminal, assigneeOf(row)
		default:
			rung, named = RungClaim, assigneeOf(row)
		}
	case model.EventMentioned:
		rung, named = RungMention, eventString(e, "at")
	case model.EventPRFact:
		switch to := eventString(e, "to"); to {
		case model.PRStateMerged:
			rung, named = RungTerminal, assigneeOf(row)
		case model.PRVerdictPass, model.PRVerdictFail:
			rung, named = RungVerdict, authorOf(row)
		}
	}
	if rung == RungNone {
		return Decision{}
	}
	// The self-wake suppression (the doc above): a named target that is
	// the actor just acted — it is not idle, and a wake is for an idle
	// agent.
	if named != "" && named == e.Actor {
		return Decision{}
	}
	return namedDecision(rung, named, row, roster)
}

// namedDecision is the one decision shape every rule reduces to: the
// named target, or — when the named field is empty — the fallback rung
// (the R4 candidate set over the roster's live agents).
func namedDecision(rung Rung, named string, row *model.Task, roster []model.Agent) Decision {
	if named != "" {
		return Decision{Target: named, Rung: rung}
	}
	candidates, route := FallbackCandidates(row, roster)
	return Decision{Rung: RungFallback, Candidates: candidates, Route: route}
}

// FallbackCandidates is the dispatcher's R4 candidate pick, preserved
// in-bar (docs/dispatcher-engagement.md §3): the roster's live agents,
// sorted by name, LESS the row's creator (the self-review law, LIA-807:
// a wake target must differ from the row's creator — the creator of a
// row is never a fallback candidate for it, on either route). When the
// row carries labels and at least one live agent's capability set
// intersects them, just the intersecting agents (route capability).
// Availability over specialization: no intersection, all live agents
// (route rr) — a row must never stall waiting for a specialist that
// does not exist. An empty candidate set (the creator is the only live
// agent) picks nobody: the not-reached rung of the fallback chain is
// the owner's queue, never a self-wake.
//
// The core is the shared set arithmetic (model.CapabilityIntersection —
// the dispatcher's own core): preserved, not reinvented.
func FallbackCandidates(row *model.Task, roster []model.Agent) (candidates []string, route string) {
	creator := ""
	if row != nil {
		creator = row.CreatedBy
	}
	var live []string
	for _, a := range roster {
		if a.Alive && a.Name != creator {
			live = append(live, a.Name)
		}
	}
	sort.Strings(live)
	var labels []string
	if row != nil {
		labels = row.Labels
	}
	if len(labels) > 0 {
		var inter []string
		for _, a := range roster {
			if a.Alive && a.Name != creator && model.CapabilityIntersection(a.Capabilities, labels) > 0 {
				inter = append(inter, a.Name)
			}
		}
		if len(inter) > 0 {
			sort.Strings(inter)
			return inter, RouteCapability
		}
	}
	return live, RouteRR
}

// Pick is the fallback rung's selection: round-robin over the candidate
// set, keyed by the caller's counter — the dispatcher's rr pointer,
// owned by the caller (the seam's process-local counter: a fairness
// heuristic, not board state) so the pick stays pure. An empty set picks
// nothing ("": no one to wake).
func Pick(candidates []string, counter int64) string {
	if len(candidates) == 0 {
		return ""
	}
	i := counter % int64(len(candidates))
	if i < 0 {
		i += int64(len(candidates))
	}
	return candidates[i]
}

// engage is the publish-seam invocation of the engagement decision
// (docs/dispatcher-engagement.md §2/§3/§4): for one committed event, run
// the law and write its consequences beside it. The delivery outcome
// (Ch 1+3, LIA-755) is the record for every engagement: the target
// (named, or the fallback's pick) with a held channel writes the
// delivered ack — received, never acted — and without one writes the
// not-reached event (the reachability law: no delivery to an agent
// with no held channel, never a silent drop). The fallback rung
// additionally writes the fallback-fired record (the board's candidate
// pick) before the outcome — the decision first, the delivery second
// (§2's order). A self-wake (the actor named) and an unclaimed kind
// are not engagements: no record of any kind.
//
// It returns the new records' seqs (the caller publishes them — after
// the trigger, in increasing order, so a woken long-poll reader sees
// them committed, not mid-write), and nil when no record was written.
//
// Telemetry discipline (the sinkEvent law): the decision must not shadow
// the committed state — a read failure skips the engagement silently,
// and the new log rows never mutate a row.
func (c *Core) engage(ctx context.Context, seq int64) []int64 {
	e, err := store.GetEventBySeq(ctx, c.db, seq)
	if err != nil || e == nil {
		return nil
	}
	ev := toModelEvent(e)
	// GetEventBySeq leaves TaskKey nil (the raw read resolves no key) —
	// resolve it: the decision reads the row, and the record the law
	// writes keeps the task ref.
	if ev.Task == nil && e.TaskID != nil {
		if k, err := store.TaskKeyByID(ctx, c.db, *e.TaskID); err == nil {
			ev.Task = &k
		}
	}
	// The law's claim is a closed vocabulary: anything else is not an
	// engagement (never a guess).
	switch ev.Kind {
	case model.EventClaimed, model.EventClaimExpired, model.EventTaskMoved, model.EventMentioned, model.EventPRFact:
	default:
		return nil
	}
	row, roles := c.engageContext(ctx, ev)
	// The roster (the fallback's target set) is read only when the law
	// says "no named target": a named target (the common case) needs no
	// target set, and a nil roster is total in Decide (an empty
	// candidate set — no one to wake).
	d := Decide(ev, row, roles, nil)
	if d.Rung == RungNone {
		return nil // not an engagement, or a suppressed self-wake: no record
	}
	if d.Rung != RungFallback {
		// A named target: no fallback-fired (the pick is the row's own
		// field), only the delivery outcome.
		return c.deliveryOutcome(ctx, ev, d.Target, "", d.Rung)
	}
	roster, err := c.WhoBoard(ctx, ev.Board)
	if err != nil {
		return nil
	}
	d = Decide(ev, row, roles, roster)
	target := Pick(d.Candidates, c.rrCounter.Add(1))
	if target == "" {
		// No live agent: nothing to wake (the owner's queue is the
		// chain's last rung — the attention sweep's not-reached mark).
		return nil
	}
	var seqs []int64
	if s := c.writeEngagementRecord(ctx, ev, model.EventFallbackFired, target, d.Route); s != 0 {
		seqs = append(seqs, s)
	}
	seqs = append(seqs, c.deliveryOutcome(ctx, ev, target, d.Route, d.Rung)...)
	return seqs
}

// deliveryOutcome writes the delivery outcome for one target (Ch 1+3,
// the reachability law §4): a held channel for the target is
// the reachability proof — the batch lands on its connection and the
// delivered ack records it (received, never acted); no channel writes
// the not-reached event (first-class and board-visible, never a silent
// drop). The routing gate is the registry alone: the touch-based
// reading (who, the dead-reviewer reflex) is untouched.
//
// The mass-flood guard (§12) sits inside the delivered branch: a
// held channel that is over its per-agent, per-window delivered-wake
// cap records wake-limited instead of delivered — the wake is
// suppressed (queued for redelivery, LIA-1005), the work is never lost
// (the claim/pull path is independent of the wake).
func (c *Core) deliveryOutcome(ctx context.Context, ev model.Event, target, route string, rung Rung) []int64 {
	kind := model.EventNotReached
	if c.HasChannel(ev.Board, target) {
		// The mass-flood guard (docs/dispatcher-engagement.md §12): a
		// per-agent, per-window hard cap on delivered wakes. Within
		// the cap the wake is delivered; over it the wake is
		// suppressed (wake-limited, board-visible) and QUEUED for
		// redelivery (LIA-1005 — the cap shapes, it never drops).
		if c.wakeLimiter.allow(ev.Board, target, c.clock.Now()) {
			kind = model.EventDelivered
		} else {
			kind = model.EventWakeLimited
		}
	}
	s := c.writeEngagementRecord(ctx, ev, kind, target, route)
	if s == 0 {
		return nil
	}
	if kind == model.EventWakeLimited && ev.Task != nil && c.cappedWakes != nil {
		// The redelivery queue (wake_redelivery.go, LIA-1005): the
		// capped wake is queued (bounded per key; overflow drops the
		// oldest — the wake-limited record is the pull-visible trace).
		// A row-less trigger has nothing to brief and is never queued.
		// The push sits behind the record-write gate above (s != 0): a
		// cap-time record-write failure returns before the queue, so the
		// wake is neither recorded nor queued — the engage seam's
		// silent-degrade applied to the queue too.
		c.cappedWakes.push(cappedWake{
			board:      ev.Board,
			agent:      target,
			taskKey:    *ev.Task,
			target:     target,
			route:      route,
			rung:       rung,
			triggerSeq: ev.Seq,
		})
	}
	return []int64{s}
}

// engageContext reads the decision's row and role inputs for one event.
// Telemetry discipline: a read failure yields nils — the decision then
// names no target (an empty field takes the fallback rung, and an empty
// roster picks nothing), never a guess.
func (c *Core) engageContext(ctx context.Context, ev model.Event) (*model.Task, map[string]model.Role) {
	var row *model.Task
	if ev.Task != nil {
		if ts, err := c.GetTask(ctx, ev.Board, *ev.Task, ""); err == nil {
			row = ts.Task
		}
	}
	var roles map[string]model.Role
	if _, wf, err := c.boardAndWorkflow(ctx, c.db, ev.Board); err == nil {
		roles = wf.StatusRoles()
	}
	return row, roles
}

// writeFallbackFired writes the fallback-fired record — the durable
// trace of the board's own wake decision — through the shared
// engagement-record writer (see writeEngagementRecord for the write
// law).
func (c *Core) writeFallbackFired(ctx context.Context, ev model.Event, target, route string) int64 {
	return c.writeEngagementRecord(ctx, ev, model.EventFallbackFired, target, route)
}

// writeEngagementRecord writes one engagement record (fallback-fired,
// delivered, not-reached, wake-limited — the engagement events of
// docs/dispatcher-engagement.md §2/§7/§12) in its own transaction (the
// trigger event is already committed; this is a new log row, not a
// mutation).
// It returns the record's seq for the caller to publish (the publish
// seam orders it after the trigger, so a woken long-poll reader sees
// it committed). The record is board-scoped; the row's key rides the
// task ref while the row stands (a gone row leaves the ref null — the
// trigger's seq is the link).
//
// A write failure is silent (the record is audit, not state — the
// trigger event is the durable record of the engagement's cause) and
// returns 0.
func (c *Core) writeEngagementRecord(ctx context.Context, ev model.Event, kind model.EventKind, target, route string) int64 {
	var taskID int64
	if ev.Task != nil {
		if t, err := store.GetTaskByBoardKey(ctx, c.db, ev.Board, *ev.Task); err == nil && t != nil {
			taskID = t.ID
		}
	}
	var newSeq int64
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, _, err := c.boardAndWorkflow(ctx, tx, ev.Board)
		if err != nil {
			return err
		}
		var ref *int64
		if taskID != 0 {
			ref = &taskID
		}
		s, err := store.AppendEvent(ctx, tx, b.Key, ref, string(kind), "board",
			dataJSON(map[string]any{
				"target": target,
				"source": ev.Seq,
				"route":  route,
			}), c.clock.Now())
		if err != nil {
			return err
		}
		newSeq = s
		return nil
	})
	if err != nil {
		return 0
	}
	return newSeq
}

// ---- the law's field readers (nil row = no field = the fallback) ------

func assigneeOf(row *model.Task) string {
	if row == nil {
		return ""
	}
	return row.Assignee
}

func reviewerOf(row *model.Task) string {
	if row == nil {
		return ""
	}
	return row.Reviewer
}

func authorOf(row *model.Task) string {
	if row == nil {
		return ""
	}
	return row.CreatedBy
}

// eventString reads one string field of the event's data payload
// (missing payload or field = "").
func eventString(e model.Event, key string) string {
	if m, ok := e.Data.(map[string]any); ok {
		s, _ := m[key].(string)
		return s
	}
	return ""
}
