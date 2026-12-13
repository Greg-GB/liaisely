// SPDX-License-Identifier: AGPL-3.0-only

// engage_test.go — the engagement decision's pins (Ch 2 of
// docs/dispatcher-engagement.md): the table test over the claimed
// kinds' full shape space (every kind × row shape: assigned /
// unassigned, review with/without reviewer, mentioned, terminal,
// verdicted), the property pin (a seeded random walk over legal
// shapes, cross-checked against an independently written oracle),
// the fallback rung (the dispatcher's R4 candidate pick, preserved
// in-bar), and the publish seam (the fallback-fired record — and
// what the seam must not write).
package logic

import (
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// ---- the table: every claimed kind × row shape -------------------------

func TestDecideTable(t *testing.T) {
	roles := map[string]model.Role{
		"backlog":     model.RoleStart,
		"ready":       model.RoleReady,
		"in_progress": model.RoleActive,
		"review":      model.RoleReview,
		"blocked":     model.RoleBlocked,
		"done":        model.RoleEnd,
		"cancelled":   model.RoleEnd,
	}
	roster := []model.Agent{
		{Name: "alpha", Alive: true},
		{Name: "beta", Alive: true},
		{Name: "gamma", Alive: false}, // dead: never a candidate
	}
	full := &model.Task{Key: "T-1", Assignee: "alpha", Reviewer: "beta", CreatedBy: "gamma"}
	bare := &model.Task{Key: "T-2"}
	// The fallback rung's answer on this roster: the live agents,
	// sorted (gamma is dead).
	fb := Decision{Rung: RungFallback, Candidates: []string{"alpha", "beta"}, Route: RouteRR}

	cases := []struct {
		name string
		ev   model.Event
		row  *model.Task
		want Decision
	}{
		// rule 1 — a claim / move of a row → its assignee
		{
			// The claim's actor IS the new assignee (the claimer) —
			// the self-wake suppression: no engagement.
			name: "claimed: the claimer is the assignee — self-wake suppressed",
			ev:   model.Event{Kind: model.EventClaimed, Task: str("T-1"), Actor: "alpha", Data: map[string]any{"ttl_min": 30}},
			row:  full,
			want: Decision{},
		},
		{
			// A claimed event whose named target differs from the
			// actor (a legal shape for the pure function) engages.
			name: "claimed: a target other than the actor — names the assignee",
			ev:   model.Event{Kind: model.EventClaimed, Task: str("T-1"), Actor: "beta", Data: map[string]any{"ttl_min": 30}},
			row:  full,
			want: Decision{Target: "alpha", Rung: RungClaim},
		},
		{
			name: "claimed: an unassigned row takes the fallback",
			ev:   model.Event{Kind: model.EventClaimed, Task: str("T-2"), Actor: "beta"},
			row:  bare,
			want: fb,
		},
		{
			name: "claimed: a gone row (nil) takes the fallback — total, not a guess",
			ev:   model.Event{Kind: model.EventClaimed, Task: str("T-9"), Actor: "beta"},
			row:  nil,
			want: fb,
		},
		{
			// The reaper is the actor; the row keeps its (lapsed)
			// assignee → names the assignee (actor ≠ target).
			name: "claim-expired: the board reaps; the row keeps an assignee",
			ev:   model.Event{Kind: model.EventClaimExpired, Task: str("T-1"), Actor: "board"},
			row:  full,
			want: Decision{Target: "alpha", Rung: RungClaim},
		},
		{
			// The drip law: a lapse is a passive return to the pool, not
			// a call to action. An unassigned row after a lapse names no
			// rung — no fallback pick, no wake. (The counter to the case
			// above, where the row keeps an assignee and names it.)
			name: "claim-expired: the reap clears the assignee — no rung (the drip law)",
			ev:   model.Event{Kind: model.EventClaimExpired, Task: str("T-2"), Actor: "board"},
			row:  bare,
			want: Decision{},
		},
		{
			// The assignee's own move is a self-wake: suppressed.
			name: "moved (active role) by the assignee: self-wake suppressed",
			ev:   model.Event{Kind: model.EventTaskMoved, Task: str("T-1"), Actor: "alpha", Data: map[string]any{"from": "in_progress", "to": "blocked"}},
			row:  full,
			want: Decision{},
		},
		{
			// The work rule 1 serves: a move whose actor is not the
			// named assignee.
			name: "moved (active role) by another: names the assignee",
			ev:   model.Event{Kind: model.EventTaskMoved, Task: str("T-1"), Actor: "beta", Data: map[string]any{"from": "ready", "to": "in_progress"}},
			row:  full,
			want: Decision{Target: "alpha", Rung: RungClaim},
		},
		{
			name: "moved (ready role): names the assignee (empty — the fallback)",
			ev:   model.Event{Kind: model.EventTaskMoved, Task: str("T-2"), Actor: "setup", Data: map[string]any{"from": "backlog", "to": "ready"}},
			row:  bare,
			want: fb,
		},
		{
			name: "moved (blocked role): a move, not a terminal — names the assignee",
			ev:   model.Event{Kind: model.EventTaskMoved, Task: str("T-1"), Actor: "beta", Data: map[string]any{"from": "in_progress", "to": "blocked"}},
			row:  full,
			want: Decision{Target: "alpha", Rung: RungClaim},
		},
		{
			name: "moved to an unclassified status key: the role map says nothing — the move rule",
			ev:   model.Event{Kind: model.EventTaskMoved, Task: str("T-1"), Actor: "beta", Data: map[string]any{"from": "ready", "to": "mystery"}},
			row:  full,
			want: Decision{Target: "alpha", Rung: RungClaim},
		},
		// rule 2 — a move into the review role → the named reviewer
		{
			// The mover is the assignee; the no-self-review law keeps
			// the reviewer a different agent, so the suppression
			// cannot fire here — the reviewer is named.
			name: "moved into review: names the reviewer",
			ev:   model.Event{Kind: model.EventTaskMoved, Task: str("T-1"), Actor: "alpha", Data: map[string]any{"from": "in_progress", "to": "review"}},
			row:  full,
			want: Decision{Target: "beta", Rung: RungReview},
		},
		{
			name: "moved into review: no reviewer — the fallback",
			ev:   model.Event{Kind: model.EventTaskMoved, Task: str("T-2"), Data: map[string]any{"from": "in_progress", "to": "review"}},
			row:  bare,
			want: fb,
		},
		// rule 4 — a terminal fact on a row → its holder
		{
			// The common done path: the assignee closes their own row
			// — self-wake suppressed.
			name: "moved into done by the assignee: self-wake suppressed",
			ev:   model.Event{Kind: model.EventTaskMoved, Task: str("T-1"), Actor: "alpha", Data: map[string]any{"from": "in_progress", "to": "done"}},
			row:  full,
			want: Decision{},
		},
		{
			// The operator's forced move: names the holder
			// (actor ≠ target).
			name: "moved into done by the operator: names the holder",
			ev:   model.Event{Kind: model.EventTaskMoved, Task: str("T-1"), Actor: "owner", Data: map[string]any{"from": "in_progress", "to": "done"}},
			row:  full,
			want: Decision{Target: "alpha", Rung: RungTerminal},
		},
		{
			name: "moved into cancelled: names the holder",
			ev:   model.Event{Kind: model.EventTaskMoved, Task: str("T-1"), Actor: "owner", Data: map[string]any{"from": "ready", "to": "cancelled"}},
			row:  full,
			want: Decision{Target: "alpha", Rung: RungTerminal},
		},
		{
			name: "moved into an end role: no holder — the fallback",
			ev:   model.Event{Kind: model.EventTaskMoved, Task: str("T-2"), Actor: "owner", Data: map[string]any{"from": "in_progress", "to": "done"}},
			row:  bare,
			want: fb,
		},
		{
			// The poller observes the merge; the holder is the
			// assignee (actor ≠ target).
			name: "pr merged: names the holder",
			ev:   model.Event{Kind: model.EventPRFact, Task: str("T-1"), Actor: "board-poller", Data: map[string]any{"pr": 7, "from": "open", "to": "merged"}},
			row:  full,
			want: Decision{Target: "alpha", Rung: RungTerminal},
		},
		{
			name: "pr merged: no holder — the fallback",
			ev:   model.Event{Kind: model.EventPRFact, Task: str("T-2"), Actor: "board-poller", Data: map[string]any{"pr": 7, "from": "open", "to": "merged"}},
			row:  bare,
			want: fb,
		},
		// rule 5 — a verdict on the row's PR fact → its author
		{
			// The reviewer verdicts; the author is a different agent.
			name: "verdict pass (first): names the author",
			ev:   model.Event{Kind: model.EventPRFact, Task: str("T-1"), Actor: "beta", Data: map[string]any{"pr": 7, "from": nil, "to": "pass", "note": "clean"}},
			row:  full,
			want: Decision{Target: "gamma", Rung: RungVerdict},
		},
		{
			name: "verdict fail (changed): names the author",
			ev:   model.Event{Kind: model.EventPRFact, Task: str("T-1"), Actor: "beta", Data: map[string]any{"pr": 7, "from": "pass", "to": "fail", "note": "fix the gate"}},
			row:  full,
			want: Decision{Target: "gamma", Rung: RungVerdict},
		},
		{
			// The author verdicts their own PR (the engine refuses it
			// at the approve gate; the law stays total): self-wake
			// suppressed.
			name: "verdict by the author: self-wake suppressed",
			ev:   model.Event{Kind: model.EventPRFact, Task: str("T-1"), Actor: "gamma", Data: map[string]any{"pr": 7, "from": nil, "to": "pass", "note": "self"}},
			row:  full,
			want: Decision{},
		},
		{
			name: "verdict: no author — the fallback",
			ev:   model.Event{Kind: model.EventPRFact, Task: str("T-2"), Actor: "beta", Data: map[string]any{"pr": 7, "to": "pass"}},
			row:  bare,
			want: fb,
		},
		// pr-fact shapes the law does not claim
		{
			name: "pr open: not claimed",
			ev:   model.Event{Kind: model.EventPRFact, Task: str("T-1"), Data: map[string]any{"pr": 7, "from": nil, "to": "open"}},
			row:  full,
			want: Decision{},
		},
		{
			name: "pr closed (not merged): not claimed",
			ev:   model.Event{Kind: model.EventPRFact, Task: str("T-1"), Data: map[string]any{"pr": 7, "from": "open", "to": "closed"}},
			row:  full,
			want: Decision{},
		},
		// rule 3 — a mention on a comment → the named agent
		{
			// The commenter mentions another agent.
			name: "mention: names the mentioned agent (the row is not read)",
			ev:   model.Event{Kind: model.EventMentioned, Task: str("T-1"), Actor: "beta", Data: map[string]any{"at": "zeta", "comment_id": 3}},
			row:  full,
			want: Decision{Target: "zeta", Rung: RungMention},
		},
		{
			// A self-mention: the commenter is the mentioned —
			// suppressed.
			name: "mention of the commenter: self-wake suppressed",
			ev:   model.Event{Kind: model.EventMentioned, Task: str("T-1"), Actor: "zeta", Data: map[string]any{"at": "zeta", "comment_id": 3}},
			row:  full,
			want: Decision{},
		},
		{
			name: "mention: an empty name takes the fallback",
			ev:   model.Event{Kind: model.EventMentioned, Task: str("T-1"), Actor: "beta", Data: map[string]any{"at": ""}},
			row:  full,
			want: fb,
		},
		// unclaimed kinds — not an engagement, never a guess
		{
			name: "task-created: not claimed",
			ev:   model.Event{Kind: model.EventTaskCreated, Task: str("T-1")},
			row:  full,
			want: Decision{},
		},
		{
			name: "commented: not claimed",
			ev:   model.Event{Kind: model.EventCommented, Task: str("T-1"), Data: map[string]any{"comment_id": 3}},
			row:  full,
			want: Decision{},
		},
		{
			name: "gate-refusal: not claimed",
			ev:   model.Event{Kind: model.EventGateRefusal, Task: str("T-1"), Data: map[string]any{"pr": 7, "reason": "no-auto"}},
			row:  full,
			want: Decision{},
		},
		{
			name: "review-decision: not claimed",
			ev:   model.Event{Kind: model.EventReviewDecision, Task: str("T-1")},
			row:  full,
			want: Decision{},
		},
		{
			name: "auto-merge: not claimed (the companion pr-fact carries the wake)",
			ev:   model.Event{Kind: model.EventAutoMerge, Task: str("T-1"), Data: map[string]any{"pr": 7, "merge_commit": "abc"}},
			row:  full,
			want: Decision{},
		},
		{
			name: "issue-fact closed: not claimed (the law claims pr-fact, not issue-fact)",
			ev:   model.Event{Kind: model.EventIssueFact, Task: str("T-1"), Data: map[string]any{"issue": 4, "to": "closed"}},
			row:  full,
			want: Decision{},
		},
		{
			name: "claim-exempted: an engine mark, not a claim",
			ev:   model.Event{Kind: model.EventClaimExempted, Task: str("T-1"), Data: map[string]any{"assignee": "alpha"}},
			row:  full,
			want: Decision{},
		},
		{
			name: "mention-unresolved: the failed-wake record, not a wake",
			ev:   model.Event{Kind: model.EventMentionUnresolved, Task: str("T-1"), Data: map[string]any{"names": []any{"nobody"}}},
			row:  full,
			want: Decision{},
		},
		{
			name: "board-level event (no task): not claimed",
			ev:   model.Event{Kind: model.EventBoardCreated, Data: map[string]any{"name": "t"}},
			row:  nil,
			want: Decision{},
		},
		// a roster with no live agents: the fallback names no one
		{
			name: "fallback with no live agent: an empty set, not a guess",
			ev:   model.Event{Kind: model.EventTaskMoved, Task: str("T-2"), Data: map[string]any{"from": "backlog", "to": "ready"}},
			row:  bare,
			want: Decision{Rung: RungFallback, Route: RouteRR},
		},
	}

	// The last case needs its own (all-dead) roster.
	for i := range cases {
		tc := &cases[i]
		t.Run(tc.name, func(t *testing.T) {
			r := roster
			if tc.name == "fallback with no live agent: an empty set, not a guess" {
				r = []model.Agent{{Name: "gamma", Alive: false}}
			}
			assertDecision(t, tc.name, Decide(tc.ev, tc.row, roles, r), tc.want)
		})
	}
}

// ---- the property pin ----------------------------------------------------

// TestDecidePropertyPin is the property pin for the decision law (the
// property-pin convention): a seeded random walk over legal
// (event, row, roles, roster) shapes asserts after every step that the
// decision names exactly the target the law names for that shape —
// cross-checked against an independently written oracle (a different
// code shape reading the same five rules, so agreement is a real
// cross-check and not a shared bug). A failure reproduces from its
// seed; stdlib only; in the bar's budget.
func TestDecidePropertyPin(t *testing.T) {
	const seeds = 50
	const steps = 40
	for seed := int64(1); seed <= seeds; seed++ {
		rng := rand.New(rand.NewSource(seed))
		for step := 0; step < steps; step++ {
			ev := randomEvent(rng)
			row := randomRow(rng)
			roles := randomRoles(rng)
			roster := randomRoster(rng)
			got := Decide(ev, row, roles, roster)
			want := oracleDecide(ev, row, roles, roster)
			assertDecision(t, fmt.Sprintf("seed %d step %d (kind %s)", seed, step, ev.Kind), got, want)
		}
	}
}

// oracleDecide is the pin's independent reading of the law: if/else
// chains and its own field reads over the same five rules
// (docs/dispatcher-engagement.md §3). It shares no code with Decide — the
// shared pieces are the model types and the fallback candidate set.
func oracleDecide(e model.Event, row *model.Task, roles map[string]model.Role, roster []model.Agent) Decision {
	data, _ := e.Data.(map[string]any)
	to, _ := data["to"].(string)
	at, _ := data["at"].(string)
	var (
		claimed bool
		rung    Rung
		named   string
	)
	switch {
	case e.Kind == model.EventClaimed:
		claimed, rung = true, RungClaim
		if row != nil {
			named = row.Assignee
		}
	case e.Kind == model.EventClaimExpired:
		// The drip law (matching Decide): a lapse is a passive return to
		// the pool, not a call to action. A nil row, or an unassigned
		// row, after a lapse names no rung (claimed stays false); only a
		// named assignee (unusual — a lapse clears the claim) does.
		if row != nil && row.Assignee != "" {
			claimed, rung, named = true, RungClaim, row.Assignee
		}
	case e.Kind == model.EventTaskMoved:
		claimed = true
		if r, ok := roles[to]; ok && r == model.RoleReview {
			rung = RungReview
			if row != nil {
				named = row.Reviewer
			}
		} else if r, ok := roles[to]; ok && r == model.RoleEnd {
			rung = RungTerminal
			if row != nil {
				named = row.Assignee
			}
		} else {
			rung = RungClaim
			if row != nil {
				named = row.Assignee
			}
		}
	case e.Kind == model.EventMentioned:
		claimed, rung, named = true, RungMention, at
	case e.Kind == model.EventPRFact && to == model.PRStateMerged:
		claimed, rung = true, RungTerminal
		if row != nil {
			named = row.Assignee
		}
	case e.Kind == model.EventPRFact && (to == model.PRVerdictPass || to == model.PRVerdictFail):
		claimed, rung = true, RungVerdict
		if row != nil {
			named = row.CreatedBy
		}
	}
	if !claimed {
		return Decision{}
	}
	// The self-wake suppression (Decide's doc): a named target that is
	// the actor just acted — not an engagement.
	if named != "" && named == e.Actor {
		return Decision{}
	}
	if named != "" {
		return Decision{Target: named, Rung: rung}
	}
	cands, route := FallbackCandidates(row, roster)
	return Decision{Rung: RungFallback, Candidates: cands, Route: route}
}

var propKinds = []model.EventKind{
	// the claimed set (the law's table):
	model.EventClaimed, model.EventClaimExpired, model.EventTaskMoved,
	model.EventMentioned, model.EventPRFact,
	// the unclaimed set (the law must return nothing for these):
	model.EventTaskCreated, model.EventCommented, model.EventGateRefusal,
	model.EventReviewDecision, model.EventAutoMerge, model.EventIssueFact,
	model.EventClaimExempted, model.EventMentionUnresolved,
}

var propTargets = []string{
	"backlog", "ready", "in_progress", "review", "blocked", "done",
	"cancelled", "merged", "closed", "open", "pass", "fail", "",
}

var propNames = []string{"", "alpha", "beta", "gamma", "zeta"}

var propCaps = []string{"web", "api", "infra"}

func randomEvent(rng *rand.Rand) model.Event {
	kind := propKinds[rng.Intn(len(propKinds))]
	data := map[string]any{}
	switch kind {
	case model.EventTaskMoved, model.EventPRFact, model.EventIssueFact:
		data["from"] = propTargets[rng.Intn(len(propTargets))]
		data["to"] = propTargets[rng.Intn(len(propTargets))]
	case model.EventMentioned:
		data["at"] = propNames[rng.Intn(len(propNames))]
	}
	ev := model.Event{Seq: int64(rng.Intn(10000) + 1), Kind: kind, Data: data}
	// The actor is drawn from the same pool as the row's fields, so
	// the walk hits the self-wake shapes (actor == named target) as
	// often as the real ones.
	ev.Actor = propNames[rng.Intn(len(propNames))]
	if rng.Intn(3) != 0 { // board-level events (no task) are legal
		k := "T-" + strconv.Itoa(rng.Intn(4)+1)
		ev.Task = &k
	}
	return ev
}

func randomRow(rng *rand.Rand) *model.Task {
	if rng.Intn(4) == 0 {
		return nil // a board-level event's row, or a gone row
	}
	row := &model.Task{
		Key:       "T-1",
		Assignee:  propNames[rng.Intn(len(propNames))],
		Reviewer:  propNames[rng.Intn(len(propNames))],
		CreatedBy: propNames[rng.Intn(len(propNames))],
	}
	if rng.Intn(2) == 0 {
		n := rng.Intn(2) + 1
		row.Labels = make([]string, n)
		for i := range row.Labels {
			row.Labels[i] = propCaps[rng.Intn(len(propCaps))]
		}
	}
	return row
}

func randomRoles(rng *rand.Rand) map[string]model.Role {
	all := []model.Role{model.RoleStart, model.RoleReady, model.RoleActive, model.RoleReview, model.RoleEnd, model.RoleBlocked}
	keys := []string{"backlog", "ready", "in_progress", "review", "blocked", "done", "cancelled"}
	m := make(map[string]model.Role, len(keys))
	for _, k := range keys {
		if rng.Intn(3) != 0 { // an unclassified key is legal: the law reads the role, not the key
			m[k] = all[rng.Intn(len(all))]
		}
	}
	return m
}

func randomRoster(rng *rand.Rand) []model.Agent {
	var out []model.Agent
	for _, n := range []string{"alpha", "beta", "gamma"} {
		a := model.Agent{Name: n, Alive: rng.Intn(2) == 1}
		if rng.Intn(2) == 0 {
			m := rng.Intn(2) + 1
			a.Capabilities = make([]string, m)
			for i := range a.Capabilities {
				a.Capabilities[i] = propCaps[rng.Intn(len(propCaps))]
			}
		}
		out = append(out, a)
	}
	return out
}

// ---- the fallback rung (the R4 candidate pick, preserved) ---------------

func TestFallbackCandidatesR4Law(t *testing.T) {
	// The target set is the live agents, sorted by name; a dead agent
	// never enters it.
	c, r := FallbackCandidates(nil, []model.Agent{
		{Name: "zed", Alive: true},
		{Name: "amy", Alive: true},
		{Name: "mia", Alive: false},
	})
	if !reflect.DeepEqual(c, []string{"amy", "zed"}) || r != RouteRR {
		t.Fatalf("live set = %v (route %s), want [amy zed] (rr)", c, r)
	}

	// The capability policy narrows to the intersecting agents.
	row := &model.Task{Labels: []string{"web"}}
	c, r = FallbackCandidates(row, []model.Agent{
		{Name: "amy", Alive: true, Capabilities: []string{"web"}},
		{Name: "zed", Alive: true, Capabilities: []string{"api"}},
	})
	if !reflect.DeepEqual(c, []string{"amy"}) || r != RouteCapability {
		t.Fatalf("intersection = %v (route %s), want [amy] (capability)", c, r)
	}

	// Availability over specialization: no intersection, all live
	// agents (route rr) — a row must never stall waiting for a
	// specialist that does not exist.
	c, r = FallbackCandidates(row, []model.Agent{
		{Name: "amy", Alive: true, Capabilities: []string{"api"}},
		{Name: "zed", Alive: true, Capabilities: []string{"infra"}},
	})
	if !reflect.DeepEqual(c, []string{"amy", "zed"}) || r != RouteRR {
		t.Fatalf("no intersection = %v (route %s), want [amy zed] (rr)", c, r)
	}

	// A dead specialist does not count toward the intersection (the
	// live filter applies before the policy).
	c, r = FallbackCandidates(row, []model.Agent{
		{Name: "amy", Alive: false, Capabilities: []string{"web"}},
		{Name: "zed", Alive: true, Capabilities: []string{"api"}},
	})
	if !reflect.DeepEqual(c, []string{"zed"}) || r != RouteRR {
		t.Fatalf("dead specialist = %v (route %s), want [zed] (rr)", c, r)
	}

	// A nil row has no labels: the plain rr set.
	c, r = FallbackCandidates(nil, []model.Agent{{Name: "amy", Alive: true, Capabilities: []string{"web"}}})
	if !reflect.DeepEqual(c, []string{"amy"}) || r != RouteRR {
		t.Fatalf("nil row = %v (route %s), want [amy] (rr)", c, r)
	}
}

// TestFallbackCandidatesCreatorExclusion pins the LIA-807 self-review
// law on the candidate pool itself: the row's creator is never a
// fallback candidate — on either route. The creator as the ONLY live
// agent empties the pool (the not-reached shape: the owner's queue, the
// chain's last rung — never a self-wake); a second live agent is named
// instead of the creator.
func TestFallbackCandidatesCreatorExclusion(t *testing.T) {
	creator := &model.Task{CreatedBy: "amy"}

	// The creator is the only live agent: empty pool (rr route — the
	// empty set picks nobody).
	c, r := FallbackCandidates(creator, []model.Agent{
		{Name: "amy", Alive: true},
		{Name: "bob", Alive: false},
	})
	if len(c) != 0 || r != RouteRR {
		t.Fatalf("creator-only pool = %v (route %s), want empty (rr)", c, r)
	}

	// Creator + another live agent: the other is named, never the
	// creator (rr route).
	c, r = FallbackCandidates(creator, []model.Agent{
		{Name: "amy", Alive: true},
		{Name: "zed", Alive: true},
	})
	if !reflect.DeepEqual(c, []string{"zed"}) || r != RouteRR {
		t.Fatalf("pool = %v (route %s), want [zed] (rr)", c, r)
	}

	// The capability route excludes the creator too. When the creator
	// intersects the labels but no other agent does, the intersection
	// is empty and the pool falls back to the live set minus the
	// creator (availability over specialization) — the creator is
	// still out.
	row := &model.Task{CreatedBy: "amy", Labels: []string{"web"}}
	c, r = FallbackCandidates(row, []model.Agent{
		{Name: "amy", Alive: true, Capabilities: []string{"web"}},
		{Name: "zed", Alive: true, Capabilities: []string{"api"}},
	})
	if !reflect.DeepEqual(c, []string{"zed"}) || r != RouteRR {
		t.Fatalf("capability pool = %v (route %s), want [zed] (rr — availability)", c, r)
	}

	// When another agent intersects, the capability route names it —
	// the creator is out of the intersection as well.
	row2 := &model.Task{CreatedBy: "amy", Labels: []string{"web"}}
	c, r = FallbackCandidates(row2, []model.Agent{
		{Name: "amy", Alive: true, Capabilities: []string{"web"}},
		{Name: "zed", Alive: true, Capabilities: []string{"web"}},
	})
	if !reflect.DeepEqual(c, []string{"zed"}) || r != RouteCapability {
		t.Fatalf("capability intersection = %v (route %s), want [zed] (capability)", c, r)
	}
}

func TestPickRoundRobin(t *testing.T) {
	c := []string{"amy", "bo", "cy"}
	if got := Pick(c, 0); got != "amy" {
		t.Fatalf("pick(0) = %s, want amy", got)
	}
	if got := Pick(c, 1); got != "bo" {
		t.Fatalf("pick(1) = %s, want bo", got)
	}
	if got := Pick(c, 2); got != "cy" {
		t.Fatalf("pick(2) = %s, want cy", got)
	}
	if got := Pick(c, 3); got != "amy" {
		t.Fatalf("pick(3) = %s, want amy (the wrap)", got)
	}
	if got := Pick(nil, 5); got != "" {
		t.Fatalf("pick(empty) = %s, want \"\" (no one to wake)", got)
	}
}

// ---- the publish seam ----------------------------------------------------

// TestEngageSeamFallbackFired: a claimed event that names no target
// writes the fallback-fired record — target, source (the trigger's
// seq), route. The round-robin pointer cycles over the board's live
// agents (the claim law: a held, unexpired claim is liveness — no
// touch needed). The rows are the OPERATOR's (off-roster: operators
// take no part in the roster — the WhoBoard exclusion), so the
// creator is never in the fallback pool (the LIA-807 exclusion is
// pinned by TestEngageSeamCreatorExclusion below).
func TestEngageSeamFallbackFired(t *testing.T) {
	e := newEnv(t, model.W1Default)
	if _, err := store.SetAgentToken(e.ctx(), e.core.db, "owner", string(model.AgentKindOperator), "tok-owner", e.clock.Now()); err != nil {
		t.Fatalf("register operator: %v", err)
	}

	// k1 enters ready unassigned: the board's only live agent is the
	// fixture's own actor (every write registers its actor — the
	// local-mode roster law). The fallback names it.
	k1 := e.addOwned(t, "first row", "owner")
	e.moveOwned(t, k1, "ready", "", "setup")
	assertFallbackFired(t, e, k1, "setup", RouteRR)

	// bob claims k1: the claimed event's named target is bob himself
	// (the claimer) — the self-wake is suppressed, and a suppressed
	// or named target writes no record.
	e.claim(t, "bob")
	if n := countKind(t, e, model.EventFallbackFired); n != 1 {
		t.Fatalf("a named target must write no fallback-fired: %d", n)
	}

	// k2 enters ready unassigned: bob (live by his held claim) and
	// setup (live by his touch) are both candidates. The pointer has
	// advanced once, so the round-robin lands on bob.
	k2 := e.addOwned(t, "second row", "owner")
	e.moveOwned(t, k2, "ready", "", "setup")
	assertFallbackFired(t, e, k2, "bob", RouteRR)
}

// TestEngageSeamCreatorExclusion pins the LIA-807 self-review law at
// the seam: the creator is never a fallback candidate for their own
// row. A row created and moved by the board's only live agent writes
// NO fallback-fired record — the empty candidate set is the
// not-reached shape (the owner's queue), never a self-wake. Once a
// second agent is live, the row's pool is non-empty again and the
// fallback names the other agent.
func TestEngageSeamCreatorExclusion(t *testing.T) {
	e := newEnv(t, model.W1Default)

	// k1 enters ready unassigned; the fixture actor ("setup") is both
	// the row's creator and the board's only live agent. The creator
	// exclusion empties the pool: no record.
	k1 := e.add(t, "setup's own row", nil).Key
	e.move(t, k1, "ready", "", "setup")
	if n := countKind(t, e, model.EventFallbackFired); n != 0 {
		t.Fatalf("creator-only pool must write no fallback-fired: %d", n)
	}

	// bob claims k1 (the claim registers bob live — a held claim is
	// liveness). A NEW row (creator setup) entering ready now has a
	// non-empty pool: the fallback names bob, the non-creator.
	e.claim(t, "bob")
	k2 := e.add(t, "second row", nil).Key
	e.move(t, k2, "ready", "", "setup")
	assertFallbackFired(t, e, k2, "bob", RouteRR)
}

// TestEngageSeamOperatorOnly: an operator performs the writes
// (operators take no part in the roster — the WhoBoard exclusion), and
// the fixture actor's board-creation touch is aged out, so the board
// has NO live agent: an unassigned ready move and a comment write
// nothing. Nothing to wake is not a silent drop of a named target — it
// is an empty candidate set, and the law says nothing.
func TestEngageSeamOperatorOnly(t *testing.T) {
	e := newEnv(t, model.W1Default)
	if _, err := store.SetAgentToken(e.ctx(), e.core.db, "owner", string(model.AgentKindOperator), "tok-owner", e.clock.Now()); err != nil {
		t.Fatalf("register operator: %v", err)
	}
	// Age out the fixture actor's board-creation touch (the liveness
	// window is 5 minutes; 10 leaves no live agent behind).
	e.clock.advance(10 * time.Minute)
	k := e.addOwned(t, "a row by the owner", "owner")
	e.moveOwned(t, k, "ready", "", "owner")
	if n := countKind(t, e, model.EventFallbackFired); n != 0 {
		t.Fatalf("no live agent must write no fallback-fired: %d", n)
	}
	// An unclaimed kind (a comment) writes nothing, with or without a
	// live agent.
	if _, err := e.core.AddComment(e.ctx(), e.board, k, "a note", "", "owner"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if n := countKind(t, e, model.EventFallbackFired); n != 0 {
		t.Fatalf("an unclaimed kind must write no fallback-fired: %d", n)
	}
}

// TestEngageSeamCapabilityRoute: the capability policy rides the
// record — an unassigned, labelled ready move names only the live
// agent whose capabilities intersect the labels, and the route is
// recorded.
func TestEngageSeamCapabilityRoute(t *testing.T) {
	e := newEnv(t, model.W1Default)

	// Two live agents with disjoint capabilities (plus the fixture's
	// actor, who carries none).
	k1 := e.add(t, "held by bob", nil).Key
	e.move(t, k1, "ready", "", "setup")
	e.claim(t, "bob")
	k3 := e.add(t, "held by carol", nil).Key
	e.move(t, k3, "ready", "", "setup")
	e.claim(t, "carol")
	if err := store.SetAgentCapabilities(e.ctx(), e.core.db, "bob", []string{"web"}, e.clock.Now()); err != nil {
		t.Fatalf("bob capabilities: %v", err)
	}
	if err := store.SetAgentCapabilities(e.ctx(), e.core.db, "carol", []string{"api"}, e.clock.Now()); err != nil {
		t.Fatalf("carol capabilities: %v", err)
	}

	// k2 enters ready unassigned, labelled web: only bob intersects.
	k2 := e.add(t, "web-labelled", func(s *model.TaskSpec) { s.Labels = []string{"web"} }).Key
	e.move(t, k2, "ready", "", "setup")
	assertFallbackFired(t, e, k2, "bob", RouteCapability)
}

// TestEngageSeamTerminalFact: a move into an end role on an unassigned
// row is rule 4 with no holder — the fallback, with the trigger's seq
// as the record's source. The row is another agent's (amy): the
// creator is out of the fallback pool (LIA-807), the fixture actor is
// the named target.
func TestEngageSeamTerminalFact(t *testing.T) {
	e := newEnv(t, model.W1Default)
	k := e.addOwned(t, "a row that ends unassigned", "amy")
	e.move(t, k, "ready", "", "setup")
	e.move(t, k, "done", "shipped", "setup")
	assertFallbackFired(t, e, k, "setup", RouteRR)
}

// ---- helpers -------------------------------------------------------------

// addOwned / moveOwned are the fixture's add/move under a NAMED actor
// (the env helpers hardcode "setup"; the operator case names its own).
func (e *env) addOwned(t *testing.T, title, actor string) string {
	t.Helper()
	tau, err := e.core.CreateTask(e.ctx(), e.board, model.TaskSpec{Title: title, Priority: 2}, actor)
	if err != nil {
		t.Fatalf("create task %q: %v", title, err)
	}
	return tau.Key
}

func (e *env) moveOwned(t *testing.T, key, to, note, actor string) *model.Task {
	t.Helper()
	e.holdAllChannels(t)
	e.holdChannel(t, actor)
	out, err := e.core.MoveTask(e.ctx(), e.board, key, to, note, nil, actor)
	if err != nil {
		t.Fatalf("move %s -> %s: %v", key, to, err)
	}
	return out
}

func str(s string) *string { return &s }

func countKind(t *testing.T, e *env, kind model.EventKind) int {
	t.Helper()
	n := 0
	for _, ev := range e.events(t, 0) {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

// assertFallbackFired checks the k row's LATEST fallback-fired record:
// its target, its route, and its source — the seq of the row's LATEST
// task-moved, the trigger the record stands for.
func assertFallbackFired(t *testing.T, e *env, key, wantTarget, wantRoute string) {
	t.Helper()
	var trigger, got model.Event
	for _, ev := range e.events(t, 0) {
		if ev.Task == nil || *ev.Task != key {
			continue
		}
		if ev.Kind == model.EventTaskMoved && ev.Seq > trigger.Seq {
			trigger = ev
		}
		if ev.Kind == model.EventFallbackFired && ev.Seq > got.Seq {
			got = ev
		}
	}
	if trigger.Seq == 0 {
		t.Fatalf("no task-moved for %s", key)
	}
	if got.Seq == 0 {
		t.Fatalf("no fallback-fired record for %s", key)
	}
	m, ok := got.Data.(map[string]any)
	if !ok {
		t.Fatalf("fallback-fired data is not an object: %T", got.Data)
	}
	if m["target"] != wantTarget {
		t.Fatalf("target = %v, want %s", m["target"], wantTarget)
	}
	src, ok := m["source"].(float64) // JSON numbers decode as float64
	if !ok || int64(src) != trigger.Seq {
		t.Fatalf("source = %v, want the trigger's seq %d", m["source"], trigger.Seq)
	}
	if m["route"] != wantRoute {
		t.Fatalf("route = %v, want %s", m["route"], wantRoute)
	}
}

func assertDecision(t *testing.T, where string, got, want Decision) {
	t.Helper()
	if got.Rung != want.Rung {
		t.Fatalf("%s: rung = %q, want %q", where, got.Rung, want.Rung)
	}
	if got.Target != want.Target {
		t.Fatalf("%s: target = %q, want %q", where, got.Target, want.Target)
	}
	if got.Route != want.Route {
		t.Fatalf("%s: route = %q, want %q", where, got.Route, want.Route)
	}
	if !reflect.DeepEqual(normalize(got.Candidates), normalize(want.Candidates)) {
		t.Fatalf("%s: candidates = %v, want %v", where, normalize(got.Candidates), normalize(want.Candidates))
	}
}

func normalize(in []string) []string {
	if in == nil {
		return []string{}
	}
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}
