// SPDX-License-Identifier: AGPL-3.0-only

// wake_test.go — the wake payload's size law (docs/dispatcher-engagement.md
// §6, LIA-756): the shed order (related work → recent events →
// dependency summaries → law summary), the never-shed floor (the row and
// the reason), and the budget itself. The composer is a pure function,
// so the law is pinned here on synthetic packs; the engine's attachment
// (internal/logic/wake_test.go) pins the same law end-to-end.

package briefing

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// sizedPack builds a pack whose sections carry the given byte sizes
// (0 = the section absent). The sizes are payload bytes — the JSON
// envelope adds a little, so the fixtures leave margin on both sides
// of the budget.
func sizedPack(task, reason, related, events, deps, law int) *model.TaskBriefing {
	p := &model.TaskBriefing{
		Task: &model.Task{Key: "T-1", Title: strings.Repeat("t", task)},
	}
	if reason > 0 {
		p.Reason = &model.Event{Seq: 9, Kind: model.EventTaskMoved, Data: map[string]any{"note": strings.Repeat("r", reason)}}
	}
	if related > 0 {
		p.RelatedWork = []model.RelatedNote{{Key: "NT-1", Task: "T-2", Title: "n", Body: strings.Repeat("b", related)}}
	}
	if events > 0 {
		p.Events = []model.Event{{Seq: 8, Kind: model.EventTaskMoved, Data: map[string]any{"note": strings.Repeat("e", events)}}}
	}
	if deps > 0 {
		p.Blockers = []model.DepRef{{Key: strings.Repeat("d", deps), Status: "ready"}}
	}
	if law > 0 {
		p.Law = model.LawSummary{Review: model.ReviewConf{GatedBy: strings.Repeat("g", law)}}
	}
	return p
}

// TestShedOrder — the §6 shed order, one section at a time: each
// fixture is over the budget and sheds exactly the sections the order
// names, in order. The row and the reason survive every case.
func TestShedOrder(t *testing.T) {
	cases := []struct {
		name        string
		pack        *model.TaskBriefing
		wantRelated bool
		wantEvents  bool
		wantDeps    bool
		wantLaw     bool
	}{
		{
			// Over by the related section alone: it sheds, the rest stands.
			name: "related only", pack: sizedPack(2000, 2000, 26000, 5000, 1000, 1000),
			wantRelated: false, wantEvents: true, wantDeps: true, wantLaw: true,
		},
		{
			// Over after the related sheds too: the events shed next.
			name: "related + events", pack: sizedPack(2000, 2000, 12000, 30000, 1000, 1000),
			wantRelated: false, wantEvents: false, wantDeps: true, wantLaw: true,
		},
		{
			// Over after both: the dependency summaries shed next.
			name: "related + events + deps", pack: sizedPack(2000, 2000, 4000, 1000, 30000, 1000),
			wantRelated: false, wantEvents: false, wantDeps: false, wantLaw: true,
		},
		{
			// Over through the last sheddable section: the law sheds
			// last, the floor stands.
			name: "all four", pack: sizedPack(2000, 2000, 5000, 5000, 5000, 32000),
			wantRelated: false, wantEvents: false, wantDeps: false, wantLaw: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Precondition: the untrimmed pack is over the budget (the
			// fixtures are sized with margin on both sides).
			if sz := PackSize(tc.pack); sz <= WakeBudget {
				t.Fatalf("fixture is not over the budget: %d <= %d", sz, WakeBudget)
			}
			out := ShedToBudget(tc.pack)
			if sz := PackSize(out); sz > WakeBudget {
				t.Fatalf("shed pack is over the budget: %d > %d", sz, WakeBudget)
			}
			if got := out.RelatedWork == nil; got != !tc.wantRelated {
				t.Errorf("related work shed=%v, want shed=%v", got, !tc.wantRelated)
			}
			if got := out.Events == nil; got != !tc.wantEvents {
				t.Errorf("events shed=%v, want shed=%v", got, !tc.wantEvents)
			}
			if got := (out.Blockers == nil && out.Blockees == nil); got != !tc.wantDeps {
				t.Errorf("deps shed=%v, want shed=%v", got, !tc.wantDeps)
			}
			if tc.wantLaw && (out.Law.Review.GatedBy == "" && out.Law.Claim.From == "") {
				t.Error("the law summary was shed before its turn in the order")
			}
			// The floor never sheds.
			if out.Task == nil || out.Task.Key != "T-1" || out.Task.Title == "" {
				t.Error("the row was shed; the row is never shed")
			}
			if tc.pack.Reason != nil && (out.Reason == nil || out.Reason.Seq != 9) {
				t.Error("the reason was shed; the reason is never shed")
			}
		})
	}
}

// TestShedNoOp — an in-budget pack passes through byte-for-byte.
func TestShedNoOp(t *testing.T) {
	p := sizedPack(100, 100, 100, 100, 100, 100)
	before, _ := json.Marshal(p)
	out := ShedToBudget(p)
	after, _ := json.Marshal(out)
	if !bytes.Equal(before, after) {
		t.Fatalf("an in-budget pack must pass through untouched:\nbefore: %s\nafter:  %s", before, after)
	}
}

// TestShedFloorNever — a pack that is over the budget on the floor
// alone (the row + the reason, with nothing sheddable left) is
// returned as-is: the shed sheds in order, it never truncates the
// floor. Total-ness of the trim is the board's property (the input
// caps keep the floor under the budget), not the function's.
func TestShedFloorNever(t *testing.T) {
	p := sizedPack(40000, 40000, 0, 0, 0, 0)
	if sz := PackSize(p); sz <= WakeBudget {
		t.Fatalf("fixture is not over the budget: %d", sz)
	}
	before, _ := json.Marshal(p)
	out := ShedToBudget(p)
	after, _ := json.Marshal(out)
	if !bytes.Equal(before, after) {
		t.Fatalf("the floor must never be shed:\nbefore: %d bytes\nafter:  %d bytes", len(before), len(after))
	}
}

// TestShedNil — nil is a no-op.
func TestShedNil(t *testing.T) {
	if out := ShedToBudget(nil); out != nil {
		t.Fatalf("nil in, want nil out: %+v", out)
	}
}
