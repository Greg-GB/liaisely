// SPDX-License-Identifier: AGPL-3.0-only

// Package summary is the one-call board read composer (M14, LIA-611):
// the pure composition of the existing service reads into the Summary
// deck — the briefing precedent (internal/briefing). No engine state,
// no new events: a deterministic function of the reads it is given.
package summary

import (
	"github.com/Greg-GB/liaisely/internal/model"
)

// Compose assembles the summary from its four reads. Every section is
// normalized to an explicit empty slice (the deck law: a quiet agent
// gets an empty deck, never null). A nil counts becomes the zero counts
// shape (empty by_status map, no waiting-on-merge block).
func Compose(board, actor string, me []model.Task, attention []model.AttentionEntry, roster []model.RosterItem, counts *model.Stats) *model.Summary {
	if me == nil {
		me = []model.Task{}
	}
	if attention == nil {
		attention = []model.AttentionEntry{}
	}
	if roster == nil {
		roster = []model.RosterItem{}
	}
	out := &model.Summary{
		Board:     board,
		Actor:     actor,
		Me:        me,
		Attention: attention,
		Roster:    roster,
		Counts:    model.SummaryCounts{ByStatus: map[string]int{}},
	}
	if counts != nil {
		if counts.ByStatus != nil {
			out.Counts.ByStatus = counts.ByStatus
		}
		out.Counts.WaitingOnMerge = counts.WaitingOnMerge
	}
	return out
}
