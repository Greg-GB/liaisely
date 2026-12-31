// SPDX-License-Identifier: AGPL-3.0-only

// evidence.go — the structured done-evidence (the evidence feature).
//
// The done gate requires a note, but the note's content was never
// validated — evidence was self-attested. The evidence feature
// extends the pinned-note-field pattern (the `cost:` report is the
// precedent) so the closing note can carry a structured evidence
// section: one line per entry, exactly
//
//	evidence: <status> — <text>
//
// with the status from the closed vocabulary (met | not-met). The
// engine checks the SHAPE (the line is well-formed: a legal status
// token, the em-dash separator, non-empty text), never the TRUTH —
// the reviewer still judges whether the evidence addresses the
// row's acceptance criteria (criteria-matching is the follow-up;
// this is the shape-check).
//
// Evidence is data, not a gate (the cost precedent): a note without
// evidence lines stores nothing (byte-for-byte the pre-feature
// world); a malformed evidence line never refuses the move — it is
// FLAGGED (one board-actor comment on the row names the offending
// lines) and not stored. The engine is the only writer (the patch
// surface never carries the field — like the cost report): the
// entries arrive on the closing note's pinned lines, parsed and
// shape-checked once at the move.
package model

// Evidence statuses: the closed vocabulary (the shape law — an
// unknown status is not an evidence line; the vocabulary is the
// parse anchor, so a note mentioning "evidence:" in prose is never
// an evidence attempt).
const (
	EvidenceStatusMet    = "met"
	EvidenceStatusNotMet = "not-met"
)

// EvidenceEntry is one structured done-evidence entry: the status
// from the closed vocabulary plus the evidence text as written.
type EvidenceEntry struct {
	// Status — one of met | not-met (closed vocabulary; the engine
	// validates it at parse time — a stored entry always carries a
	// legal status).
	Status string `json:"status"`
	// Text — the evidence line's text: the criterion and, when the
	// agent writes one, the why, as one string (non-empty; trailing
	// whitespace trimmed at parse — the engine does not split the
	// criterion from the why; the reviewer reads both).
	Text string `json:"text"`
}

// ValidEvidenceStatus reports whether s is a legal evidence status.
func ValidEvidenceStatus(s string) bool {
	switch s {
	case EvidenceStatusMet, EvidenceStatusNotMet:
		return true
	}
	return false
}
