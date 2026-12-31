// SPDX-License-Identifier: AGPL-3.0-only

// evidence.go — the structured done-evidence parse (the evidence
// feature), the pinned-note-field pattern extended to acceptance
// criteria (the `cost:` report — cost.go — is the precedent).
//
// The parse law (the why lives in model/evidence.go): the closing
// (terminal) move's note may carry evidence lines, one per entry,
// each line exactly
//
//	evidence: <status> — <text>
//
// (the lowercase `evidence` token, a colon, an optional run of
// spaces/tabs, the status from the closed vocabulary — `met` or
// `not-met` — then `—` (an em dash, spaces around it optional) and
// the entry's non-empty text: the criterion and, when written, the
// why as one string; a later em dash inside the text is text, not a
// separator; trailing whitespace is trimmed). The closed vocabulary
// is the parse ANCHOR: a line starting with `evidence:` whose text
// does not begin with a legal status token (at a word boundary —
// `metfoo` is prose, `met —` is an attempt) is prose, never an
// evidence attempt (a note mentioning "evidence:" in passing never
// reports — the cost precedent: a "cost:" mention mid-sentence is
// never a report).
//
// Shape, not truth: the engine checks the line's shape (legal
// status, separator, non-empty text), never whether the evidence
// addresses the row's acceptance criteria — the reviewer judges
// (criteria-matching is the follow-up).
//
// FLAG, not refuse (the cost precedent — evidence is data, not a
// gate): the move is never refused over an evidence line. Well-formed
// lines are stored structured (in note order); a line that IS an
// attempt (the status token present at a word boundary) but breaks
// the shape is collected as malformed and FLAGGED — the move lands,
// and one board-actor comment on the row names the offending lines
// (the row's thread is the audit surface the reviewer reads). A
// terminal move with no evidence attempts stores nothing, byte-for-
// byte the pre-feature world.
//
// Surface: the terminal move's note ONLY (any end-role status — done
// above all — via the same role==end hook the cost report rides).
// The handover note is NOT an evidence surface: handover is mid-work
// state, and the evidence belongs to the end verdict (the successor
// reports at done — the cumulative law the cost report carries).
package logic

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
)

// evidenceAttemptRe — the attempt anchor: a line that starts with
// the pinned `evidence:` token followed by a legal status token at a
// word boundary. An attempt that breaks the shape law below is
// MALFORMED (flagged, never stored); a line without the anchor is
// prose (ignored — a note may mention "evidence:" in passing).
var evidenceAttemptRe = regexp.MustCompile(`^evidence:[ \t]*(met|not-met)\b`)

// evidenceLineRe — the full shape law: the attempt plus the em-dash
// separator and a non-empty text line (the text runs to the line's
// end; trailing whitespace — spaces, tabs, a stray CR — is trimmed,
// never part of the entry).
var evidenceLineRe = regexp.MustCompile(`^evidence:[ \t]*(met|not-met)[ \t]*—[ \t]*(\S.*?)\s*$`)

// parseEvidenceNote extracts the structured evidence from a closing
// (terminal) move's note (the parse law: see the package doc). The
// second return names the lines that ARE evidence attempts but break
// the shape — flagged by the move, never stored (flag-not-refuse: the
// move is never refused over evidence). Entries keep note order.
func parseEvidenceNote(note string) (entries []model.EvidenceEntry, malformed []string) {
	for _, line := range strings.Split(note, "\n") {
		if !evidenceAttemptRe.MatchString(line) {
			continue // prose (or a non-attempt mention) — ignored
		}
		m := evidenceLineRe.FindStringSubmatch(line)
		if m == nil {
			malformed = append(malformed, line)
			continue
		}
		entries = append(entries, model.EvidenceEntry{Status: m[1], Text: m[2]})
	}
	return entries, malformed
}

// evidenceFlagMaxLines caps how many malformed lines the flag comment
// quotes (the body stays bounded; the full note rides the
// task-moved event — the comment is the flag, not the archive).
const evidenceFlagMaxLines = 5

// evidenceQuoteMaxRunes caps one quoted line (runes, not bytes — the
// cut never splits a rune).
const evidenceQuoteMaxRunes = 120

// evidenceFlagBody renders the board-actor flag comment for a closing
// move whose note carried malformed evidence lines (the
// flag-not-refuse policy: the move landed; the flag names the
// offending lines on the row's thread — the audit surface). The
// string is deterministic (the mark law: the class first); quoted
// lines are capped so the body stays bounded.
func evidenceFlagBody(malformed []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "evidence: %d malformed line(s) in the note — not stored as structured evidence (the move landed; evidence is data, not a gate):", len(malformed))
	for i, line := range malformed {
		if i == evidenceFlagMaxLines {
			fmt.Fprintf(&b, "\n... and %d more", len(malformed)-evidenceFlagMaxLines)
			break
		}
		b.WriteString("\n- ")
		b.WriteString(evidenceQuoteLine(line))
	}
	return b.String()
}

// evidenceQuoteLine bounds one quoted malformed line for the flag
// comment (a rune cut, so the body never splits a rune).
func evidenceQuoteLine(line string) string {
	r := []rune(line)
	if len(r) <= evidenceQuoteMaxRunes {
		return line
	}
	return string(r[:evidenceQuoteMaxRunes]) + "..."
}
