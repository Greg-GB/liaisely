// SPDX-License-Identifier: AGPL-3.0-only

// wake.go — the wake payload's size law (docs/dispatcher-engagement.md §6,
// LIA-756): the pack carried on a held long-poll delivery is bounded for
// a session-start prompt, and the overflow sheds in the §6 order —
// related work first, then the recent events, then the dependency
// summaries, then the law summary. The row and the reason are NEVER
// shed: the pack is the target's entry to the work, and a pack without
// its row is not a pack.
//
// The shed is total for any pack the board can actually compose: the
// row and the reason are bounded by the input caps (a free-text field
// is a bounded byte count), so once the last sheddable section is gone
// the remainder is under the budget. The floor is a property of the
// board's data, not of this function — this function only sheds.

package briefing

import (
	"encoding/json"

	"github.com/Greg-GB/liaisely/internal/model"
)

// WakeBudget is the wake payload's size budget (bytes): sized for a
// session-start prompt — the watcher hands the pack to a session as its
// opening context, so the bound is a prompt size, not a wire size.
// 32 KiB: a full pack (the row, the reason, the dependencies, twenty
// events, the law, the 10-KiB related-work section) fits with room;
// only a pathological pack sheds.
const WakeBudget = 32 * 1024

// ShedToBudget trims b to the WakeBudget in the §6 shed order —
// related work first, then the recent events, then the dependency
// summaries (blockers and blockees are one section: the row's
// dependency edge in both directions), then the law summary. The row
// and the reason are never shed. The trim is one step at a time: as
// soon as the pack fits, the remaining sections stand. A nil pack is
// a no-op.
func ShedToBudget(b *model.TaskBriefing) *model.TaskBriefing {
	if b == nil || PackSize(b) <= WakeBudget {
		return b
	}
	if b.RelatedWork != nil {
		b.RelatedWork = nil
		if PackSize(b) <= WakeBudget {
			return b
		}
	}
	if b.Events != nil {
		b.Events = nil
		if PackSize(b) <= WakeBudget {
			return b
		}
	}
	if b.Blockers != nil || b.Blockees != nil {
		b.Blockers = nil
		b.Blockees = nil
		if PackSize(b) <= WakeBudget {
			return b
		}
	}
	// The law summary is the last shed: the row and the reason are the
	// floor, and the input caps keep the floor under the budget, so the
	// trim ends here total.
	b.Law = model.LawSummary{}
	return b
}

// PackSize measures the pack the way the wire will carry it: the JSON
// byte length (the conservative measure for UTF-8, the related-budget
// precedent). A marshal failure measures zero (the pack is not going
// on the wire at all, so the shed has nothing to protect).
func PackSize(b *model.TaskBriefing) int {
	if b == nil {
		return 0
	}
	d, err := json.Marshal(b)
	if err != nil {
		return 0
	}
	return len(d)
}
