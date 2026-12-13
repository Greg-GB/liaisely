// SPDX-License-Identifier: AGPL-3.0-only

// cost.go — the cost report and the cost-bound mark (LIA-445), the
// last safeguard of docs/llm-surfaces.md §1: "no row may cost more
// than X". The data-driven-halt form the law prescribes: a safeguard
// is DATA that selects from a closed vocabulary, enforced by the
// engine.
//
// The report arrives ON THE NOTE (the note is the evidence surface —
// one law, documented in the quickstart): a done (a terminal move with
// a note) or a handover note may carry the pinned field, one LINE of
// the note, exactly:
//
//	cost: <number>
//
// (the lowercase `cost` token, a colon, an optional run of spaces, a
// non-negative decimal — `3`, `3.25`; no thousands separators, no
// exponents, no currency symbols; the board's reporting unit is the
// unit the bound is expressed in). The first match wins; a note
// without a valid field reports nothing (cost reporting is data, not a
// gate — the move still lands, the note still carries the evidence).
//
// The stored value is the row's cost SO FAR (cumulative): a later
// report overwrites (the handover's successor reports the running
// total at done). The rollup sums the stored value once per row — no
// double counting.
package logic

import (
	"fmt"
	"regexp"
	"strconv"
)

// costNoteRe — the pinned parse law (see the package doc): one line,
// exactly `cost: <non-negative decimal>` — the lowercase token, the
// colon, an optional run of spaces, the number, and nothing after it
// (anchored per line (?m), so a mention of "cost:" mid-sentence is
// never a report).
var costNoteRe = regexp.MustCompile(`(?m)^cost:[ \t]*([0-9]+(?:\.[0-9]+)?)$`)

// parseCostNote extracts the report from a done/handover note. The
// second return is false when the note carries no valid field (the
// move is not refused — the note is evidence, cost is data).
func parseCostNote(note string) (float64, bool) {
	m := costNoteRe.FindStringSubmatch(note)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

// costFmt renders a cost value for the mark strings and the docs:
// the shortest exact decimal form (deterministic).
func costFmt(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// costRowMark / costBoardMark — the cost-bound mark strings (the
// existing mark law: deterministic strings, the class first). The row
// string names the row's own reported cost; the board string names the
// board total (the sum of the rows' reported costs) — the mark the
// waiting rows carry when the BOARD is over bound even though no single
// row is.
func costRowMark(cost, bound float64) string {
	return fmt.Sprintf("cost-bound: row cost %s > bound %s", costFmt(cost), costFmt(bound))
}

func costBoardMark(total, bound float64) string {
	return fmt.Sprintf("cost-bound: board total %s > bound %s", costFmt(total), costFmt(bound))
}
