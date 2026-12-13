// SPDX-License-Identifier: AGPL-3.0-only

package summary

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

func strp(s string) *string { return &s }

// TestComposeSectionsMatchTheUnderlyingReads — the composition contract
// (M14, LIA-611): every section of the deck is the underlying read,
// verbatim (same order, same elements). No re-sorting, no filtering,
// no enrichment — the composer only assembles and normalizes.
func TestComposeSectionsMatchTheUnderlyingReads(t *testing.T) {
	me := []model.Task{
		{Key: "LIA-1", Title: "first", Status: "ready"},
		{Key: "LIA-2", Title: "held", Status: "in_progress", AwaitingMergeSince: nil},
	}
	attention := []model.AttentionEntry{
		{Key: "LIA-3", Reasons: []model.AttentionReason{{Reason: "review-gate"}}},
	}
	roster := []model.RosterItem{
		{Name: "hermes", Alive: true, HeldTask: strp("LIA-2")},
	}
	counts := &model.Stats{
		ByStatus:       map[string]int{"ready": 1, "in_progress": 1},
		WaitingOnMerge: &model.WaitingOnMerge{Count: 1, Keys: []string{"LIA-2"}},
	}

	out := Compose("b", "hermes", me, attention, roster, counts)

	if out.Board != "b" || out.Actor != "hermes" {
		t.Fatalf("board/actor: got %q/%q, want b/hermes", out.Board, out.Actor)
	}
	if len(out.Me) != 2 || out.Me[0].Key != "LIA-1" || out.Me[1].Key != "LIA-2" {
		t.Fatalf("me section is not the read, verbatim: %+v", out.Me)
	}
	if len(out.Attention) != 1 || out.Attention[0].Key != "LIA-3" ||
		len(out.Attention[0].Reasons) != 1 || out.Attention[0].Reasons[0].Reason != "review-gate" {
		t.Fatalf("attention section is not the read, verbatim: %+v", out.Attention)
	}
	if len(out.Roster) != 1 || out.Roster[0].Name != "hermes" ||
		out.Roster[0].HeldTask == nil || *out.Roster[0].HeldTask != "LIA-2" {
		t.Fatalf("roster section is not the read, verbatim: %+v", out.Roster)
	}
	if out.Counts.ByStatus["ready"] != 1 || out.Counts.ByStatus["in_progress"] != 1 {
		t.Fatalf("counts by_status: %+v", out.Counts.ByStatus)
	}
	if out.Counts.WaitingOnMerge == nil || out.Counts.WaitingOnMerge.Count != 1 ||
		len(out.Counts.WaitingOnMerge.Keys) != 1 || out.Counts.WaitingOnMerge.Keys[0] != "LIA-2" {
		t.Fatalf("counts waiting_on_merge: %+v", out.Counts.WaitingOnMerge)
	}
}

// TestComposeQuietDeck — the deck law (M13, LIA-311): a quiet agent and
// a quiet board get an explicit empty deck, never null, never an error.
func TestComposeQuietDeck(t *testing.T) {
	out := Compose("b", "quiet", nil, nil, nil, nil)
	if out.Me == nil || out.Attention == nil || out.Roster == nil {
		t.Fatalf("quiet deck must carry explicit arrays, got me=%v attention=%v roster=%v",
			out.Me, out.Attention, out.Roster)
	}
	if len(out.Me) != 0 || len(out.Attention) != 0 || len(out.Roster) != 0 {
		t.Fatalf("quiet deck must be empty, got: %+v", out)
	}
	if out.Counts.ByStatus == nil || len(out.Counts.ByStatus) != 0 {
		t.Fatalf("quiet counts must carry an explicit empty map, got: %+v", out.Counts.ByStatus)
	}
	if out.Counts.WaitingOnMerge != nil {
		t.Fatalf("quiet counts must not carry a waiting-on-merge block, got: %+v", out.Counts.WaitingOnMerge)
	}
}
