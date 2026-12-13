// SPDX-License-Identifier: AGPL-3.0-only

// property_delivery_test.go — the property test for the delivery
// outcome (docs/dispatcher-engagement.md §4, LIA-755, the reachability
// law): for any (event, registry) state the walk reaches, no delivery
// is recorded for an agent without a held channel, and a missing
// channel always writes the not-reached event (the routing gate: never
// a silent drop). The case pins (the U14/U15 event tests, the e2e in
// internal/api) cover the shapes already thought of; the property
// covers the reachable-state space a bounded random walk explores, and
// it FAILs on any sequence that breaks the law, whatever the shape.
//
// The walk drives the public surface (create, move, claim, release,
// comment, patch, the registry's set/clear seams) over a small board,
// and after EVERY step it re-derives the seam's expectation from the
// walk's own post-commit row view (the law — Decide + Pick + the
// registry — run independently of the seam) and asserts the written
// events match it exactly:
//
//  1. the record-registry match — a delivered record's target holds a
//     channel, a not-reached record's target holds none (the walk is
//     single-threaded, so the registry at check time is the registry
//     at publish time);
//  2. the outcome total — a claimed trigger writes exactly the
//     records the law names (a named target: one outcome; a fallback:
//     a fallback-fired plus one outcome, only when a live agent is
//     picked), and a not-claimed trigger, a suppressed self-wake, and
//     the board's own pings write nothing;
//  3. the closed vocabulary — no record for an event kind the law does
//     not claim (never a guess);
//  4. the refusal audit — a 409-class refusal writes exactly the
//     mutation-rejected event (attempted + code, the attempt's actor),
//     rate-capped per (board, actor, task, code) over the 60s window —
//     the walk's frozen clock makes the first refusal of a key the only
//     one that writes — and a non-409 refusal writes nothing; a
//     mutation-rejected is never a claimed kind, so it carries no
//     delivery record.
//
// Seeded (a failure reproduces) and bounded (40 steps over a temp-dir
// store: inside the bar's budget).
package logic

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// delRecord is one expected engagement record (kind + target).
type delRecord struct {
	kind   model.EventKind
	target string
}

func TestPropertyDeliveryReachability(t *testing.T) {
	const seed int64 = 20261207
	e := newEnv(t, model.W1Default)
	rng := rand.New(rand.NewSource(seed))

	_, wf, err := e.core.boardAndWorkflow(e.ctx(), e.core.db, e.board)
	if err != nil {
		t.Fatalf("workflow: %v", err)
	}
	roles := wf.StatusRoles()
	agents := []string{"a", "b", "c"}
	// Pre-register the walk agents on the board: the mention resolver
	// and the fallback roster read the board scope (an unregistered
	// name is an unresolved mention, not a wake target), and the
	// static clock keeps every touched agent alive for the whole walk.
	for _, a := range agents {
		e.touchBoard(t, a)
	}

	// The walk's row view: what the seam reads post-commit (the
	// decision reads the row's own fields — status picks the rule,
	// assignee/reviewer name the target).
	type rowView struct {
		status, assignee, reviewer string
	}
	rows := map[string]rowView{}
	lastSeq := e.lastSeq(t)

	// seenReject tracks the reject cap's key space (board|actor|task|
	// code; one board here). The cap is 60s and the walk's clock is
	// frozen, so the first refusal of a key is the only one that
	// writes.
	seenReject := map[string]bool{}

	// expect runs the law (independently of the seam) for one trigger
	// against the walk's post-commit view: the records the seam must
	// write, in order. preCounter is the rr counter BEFORE the
	// operation (the seam's pick is Load()+1 — capture it before the
	// call, the seam increments inside it).
	expect := func(trigger model.Event, post rowView, preCounter int64) []delRecord {
		row := &model.Task{Status: post.status, Assignee: post.assignee, Reviewer: post.reviewer}
		d := Decide(trigger, row, roles, nil)
		if d.Rung == RungNone {
			return nil // not claimed, or a suppressed self-wake
		}
		outcome := func(target string) delRecord {
			k := model.EventNotReached
			if e.core.HasChannel(e.board, target) {
				k = model.EventDelivered
			}
			return delRecord{k, target}
		}
		if d.Rung != RungFallback {
			return []delRecord{outcome(d.Target)}
		}
		roster, err := e.core.WhoBoard(e.ctx(), e.board)
		if err != nil {
			t.Fatalf("who: %v", err)
		}
		d = Decide(trigger, row, roles, roster)
		target := Pick(d.Candidates, preCounter+1)
		if target == "" {
			return nil // no live agent: nothing to wake (no record)
		}
		return []delRecord{{model.EventFallbackFired, target}, outcome(target)}
	}

	// step is one walk step's expectation inputs.
	type step struct {
		trigger    model.Event // the trigger event (successes)
		post       rowView     // the row's post-commit view (successes)
		prefix     int         // events before the trigger in the batch (the commented sibling)
		ping       bool        // the board ping follows the trigger (a review entry)
		refused    bool        // the operation was refused
		err        error       // the refusal's error (the 409-class test)
		preCounter int64       // the rr counter before the operation
		attempted  string      // the mutation-rejected "attempted" field (refusals)
		agent      string      // the attempting actor (refusals)
		key        string      // the row (refusals)
		op         string      // the step's name (failure messages)
	}

	// check asserts the step's new events match the expectation
	// exactly: a success writes the trigger at index `prefix`, the
	// board ping (a move into review with a named reviewer — written
	// in the move's tx, published as an extra, and never a record: it
	// is not in the publish batch) right after it, then the records
	// with their target and the trigger's seq as source; a refusal
	// writes the mutation-rejected audit (or nothing, per the cap).
	check := func(s step) {
		if s.refused {
			evs := e.events(t, lastSeq)
			var code string
			is409 := false
			if me, ok := model.As(s.err); ok {
				code = me.Code
				switch code {
				case model.CodeVersionConflict, model.CodeForbiddenTransition,
					model.CodeNotReady, model.CodeChildrenOpen, model.CodePRNotMerged:
					is409 = true
				}
			}
			if !is409 {
				if len(evs) != 0 {
					t.Fatalf("%s: a non-409-class refusal wrote events: %+v", s.op, evs)
				}
			} else if seenReject[s.agent+"|"+s.key+"|"+code] {
				// The cap suppressed the repeat (frozen clock: the
				// first refusal of the key was the only writer).
				if len(evs) != 0 {
					t.Fatalf("%s: a capped refusal wrote events: %+v", s.op, evs)
				}
			} else {
				seenReject[s.agent+"|"+s.key+"|"+code] = true
				if len(evs) != 1 || evs[0].Kind != model.EventMutationRejected {
					t.Fatalf("%s: a 409-class refusal must write exactly the mutation-rejected event: %+v",
						s.op, evs)
				}
				m, _ := evs[0].Data.(map[string]any)
				if m["attempted"] != s.attempted || m["code"] != code {
					t.Fatalf("%s: mutation-rejected shape: attempted=%v code=%v, want %q / %q",
						s.op, m["attempted"], m["code"], s.attempted, code)
				}
				if evs[0].Actor != s.agent {
					t.Fatalf("%s: mutation-rejected actor = %q, want %q", s.op, evs[0].Actor, s.agent)
				}
			}
			lastSeq = e.lastSeq(t)
			return
		}
		recs := expect(s.trigger, s.post, s.preCounter)
		want := s.prefix + 1
		if s.ping {
			want++
		}
		want += len(recs)
		evs := e.events(t, lastSeq)
		if len(evs) != want {
			t.Fatalf("%s: %d new events, want %d: %+v", s.op, len(evs), want, evs)
		}
		tr := evs[s.prefix]
		if tr.Kind != s.trigger.Kind {
			t.Fatalf("%s: trigger at %d is %s, want %s: %+v", s.op, s.prefix, tr.Kind, s.trigger.Kind, tr)
		}
		idx := s.prefix + 1
		if s.ping {
			p := evs[idx]
			if p.Kind != model.EventMentioned || p.Actor != s.trigger.Actor {
				t.Fatalf("%s: expected the board ping (mentioned, actor %s) after the trigger: %+v",
					s.op, s.trigger.Actor, p)
			}
			if m, _ := p.Data.(map[string]any); m["at"] != s.post.reviewer {
				t.Fatalf("%s: ping targets %v, want reviewer %q", s.op, m["at"], s.post.reviewer)
			}
			idx++
		}
		for i, r := range recs {
			ev := evs[idx+i]
			if ev.Kind != r.kind {
				t.Fatalf("%s: record %d is %s, want %s (the record-registry match, invariant 1): %+v",
					s.op, i, ev.Kind, r.kind, ev)
			}
			m, _ := ev.Data.(map[string]any)
			if tgt, _ := m["target"].(string); tgt != r.target {
				t.Fatalf("%s: record %d targets %q, want %q", s.op, i, tgt, r.target)
			}
			src, _ := m["source"].(float64)
			if int64(src) != tr.Seq {
				t.Fatalf("%s: record %d cites source %d, want the trigger's %d", s.op, i, int64(src), tr.Seq)
			}
		}
		lastSeq = e.lastSeq(t)
	}

	// The board starts with three rows in the pool's entry role.
	keys := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		pre := e.core.rrCounter.Load()
		k := e.add(t, fmt.Sprintf("walk %d", i), nil).Key
		rows[k] = rowView{status: "backlog"}
		check(step{
			trigger: model.Event{Kind: model.EventTaskCreated, Actor: "setup", Board: e.board},
			post:    rows[k], prefix: 0, preCounter: pre,
			op: "add " + k,
		})
		keys = append(keys, k)
	}

	for stepN := 0; stepN < 40; stepN++ {
		agent := agents[rng.Intn(len(agents))]
		pre := e.core.rrCounter.Load() // the seam's pick is this + 1

		switch rng.Intn(8) {
		case 0, 7: // a move to a random status (refusals are legal and
			// audited; the expectation covers both outcomes).
			k := keys[rng.Intn(len(keys))]
			to := []string{"ready", "in_progress", "review", "done", "blocked"}[rng.Intn(5)]
			note := ""
			if to == "done" {
				note = "walk done" // the primary end status requires a note
			}
			_, err := e.core.MoveTask(e.ctx(), e.board, k, to, note, nil, agent)
			post := rows[k]
			refused := err != nil
			if !refused {
				post.status = to
				rows[k] = post
			}
			trigger := model.Event{Kind: model.EventTaskMoved, Actor: agent, Board: e.board,
				Data: map[string]any{"to": to}}
			check(step{
				trigger: trigger, post: post, prefix: 0,
				ping:    to == "review" && post.reviewer != "",
				refused: refused, err: err, preCounter: pre,
				attempted: "move -> " + to, agent: agent, key: k,
				op: fmt.Sprintf("move %s → %s (by %s)", k, to, agent),
			})

		case 1: // a named claim (self-wake: the claimer is the new
			// assignee — the law writes no record for it). An agent
			// that already holds a row heartbeats instead (one-at-a-
			// time): a new claimed event on the held row, the target
			// untouched.
			k := keys[rng.Intn(len(keys))]
			heldKey := ""
			for kk, v := range rows {
				if v.assignee == agent {
					heldKey = kk
					break
				}
			}
			_, err := e.core.ClaimTask(e.ctx(), e.board, k, agent)
			if err != nil {
				check(step{
					refused: true, err: err, preCounter: pre,
					attempted: "claim", agent: agent, key: k,
					op: fmt.Sprintf("claim %s (by %s)", k, agent),
				})
				continue
			}
			if heldKey != "" {
				// The heartbeat: a claimed event on the held row
				// (the self-wake — suppressed, no record).
				check(step{
					trigger: model.Event{Kind: model.EventClaimed, Actor: agent, Board: e.board},
					post:    rows[heldKey], prefix: 0, preCounter: pre,
					op: fmt.Sprintf("claim %s by %s (heartbeat on %s)", k, agent, heldKey),
				})
				continue
			}
			post := rows[k]
			post.assignee = agent
			post.status = "in_progress" // the claim is ready → active
			rows[k] = post
			check(step{
				trigger: model.Event{Kind: model.EventClaimed, Actor: agent, Board: e.board},
				post:    post, prefix: 0, preCounter: pre,
				op: fmt.Sprintf("claim %s (by %s)", k, agent),
			})

		case 2: // a release (the row returns to the pool: the post-state
			// has no assignee, so the decision takes the fallback
			// rung).
			k := ""
			for kk, v := range rows {
				if v.assignee == agent {
					k = kk
					break
				}
			}
			if k == "" {
				// Nothing held: the release is refused; the refusal's
				// own law decides the audit trail.
				kr := keys[rng.Intn(len(keys))]
				_, err := e.core.Release(e.ctx(), e.board, kr, "walk release", nil, agent)
				check(step{
					refused: true, err: err, preCounter: pre,
					attempted: "move -> ready", agent: agent, key: kr,
					op: fmt.Sprintf("release with nothing held (by %s)", agent),
				})
				continue
			}
			v := e.task(t, k).Version
			_, err := e.core.Release(e.ctx(), e.board, k, "walk release", &v, agent)
			post := rows[k]
			refused := err != nil
			if !refused {
				post.assignee = ""
				post.status = "ready" // the release is active → ready
				rows[k] = post
			}
			trigger := model.Event{Kind: model.EventTaskMoved, Actor: agent, Board: e.board,
				Data: map[string]any{"to": "ready", "release": true}}
			check(step{
				trigger: trigger, post: post, prefix: 0,
				refused: refused, err: err, preCounter: pre,
				attempted: "move -> ready", agent: agent, key: k,
				op: fmt.Sprintf("release %s (by %s)", k, agent),
			})

		case 3: // a comment — with a mention (the named-target rung) or
			// without (a not-claimed kind: the commented event alone).
			k := keys[rng.Intn(len(keys))]
			at := ""
			if rng.Intn(2) == 0 {
				at = agents[rng.Intn(len(agents))] // may equal the actor: a self-mention
			}
			_, err := e.core.AddComment(e.ctx(), e.board, k, "walk note", at, agent)
			if err != nil {
				check(step{
					refused: true, err: err, preCounter: pre,
					attempted: "comment", agent: agent, key: k,
					op: fmt.Sprintf("comment %s (by %s)", k, agent),
				})
				continue
			}
			post := rows[k]
			if at == "" {
				check(step{
					trigger: model.Event{Kind: model.EventCommented, Actor: agent, Board: e.board},
					post:    post, prefix: 0, preCounter: pre,
					op: fmt.Sprintf("comment %s (by %s)", k, agent),
				})
			} else {
				check(step{
					trigger: model.Event{Kind: model.EventMentioned, Actor: agent, Board: e.board,
						Data: map[string]any{"at": at}},
					post: post, prefix: 1, preCounter: pre,
					op: fmt.Sprintf("comment @%s on %s (by %s)", at, k, agent),
				})
			}

		case 4: // a reviewer patch (the row's rule-2 field; the
			// task-patched event is not claimed — no record).
			k := keys[rng.Intn(len(keys))]
			r := agents[rng.Intn(len(agents))]
			v := e.task(t, k).Version
			_, err := e.core.PatchTask(e.ctx(), e.board, k, TaskPatch{Reviewer: &r}, &v, agent)
			post := rows[k]
			refused := err != nil
			if !refused {
				post.reviewer = r
				rows[k] = post
			}
			check(step{
				trigger: model.Event{Kind: model.EventTaskPatched, Actor: agent, Board: e.board},
				post:    post, prefix: 0,
				refused: refused, err: err, preCounter: pre,
				attempted: "reviewer", agent: agent, key: k,
				op: fmt.Sprintf("patch reviewer %s on %s (by %s)", r, k, agent),
			})

		case 5, 6: // the registry's own seams (no event of any kind —
			// the registry is ephemeral by law; the events replay the
			// truth).
			a := agents[rng.Intn(len(agents))]
			if rng.Intn(2) == 0 {
				e.core.RegisterChannel(e.board, a)
			} else {
				e.core.UnregisterChannel(e.board, a)
			}
			if evs := e.events(t, lastSeq); len(evs) != 0 {
				t.Fatalf("registry seam wrote events: %+v", evs)
			}
		}
	}
}
