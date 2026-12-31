// SPDX-License-Identifier: AGPL-3.0-only

// evidence_test.go — the structured done-evidence (the evidence
// feature): the closing note's pinned `evidence:` lines, parsed and
// shape-checked once at the move (the pinned-note-field pattern
// extended to acceptance criteria — the `cost:` report the precedent).
//
// The laws pinned here:
//   - the parse law (evidence.go): a line starting with the lowercase
//     `evidence:` token + a closed-vocabulary status (met | not-met)
//     at a word boundary is an ATTEMPT; an attempt must carry the em
//     dash separator and non-empty text to be well-formed. Anything
//     else starting with `evidence:` is prose (the closed vocabulary
//     is the anchor — a note mentioning "evidence:" in passing never
//     reports, the cost precedent).
//   - the storage law: well-formed entries are stored structured (in
//     note order) on the row's evidence field; the engine is the only
//     writer (the patch surface never carries it).
//   - the flag-not-refuse law (the cost precedent — evidence is data,
//     not a gate): the move is NEVER refused over an evidence line; a
//     malformed attempt is flagged (one board-actor comment on the row
//     names the offending lines) and not stored. A note with no
//     evidence attempts stores nothing, byte-for-byte the pre-feature
//     world.
//   - the surface law: the terminal move's note ONLY (any end-role
//     status); the handover note is not an evidence surface (the
//     evidence belongs to the end verdict).
package logic

import (
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// TestParseEvidenceNote — the parse law's shapes (case table, the
// cost_test idiom): well-formed entries, malformed attempts, and the
// prose that is never an attempt.
func TestParseEvidenceNote(t *testing.T) {
	ok := []struct {
		note    string
		want    []model.EvidenceEntry
		malform int
	}{
		{
			note: "evidence: met — the bar is green",
			want: []model.EvidenceEntry{{Status: "met", Text: "the bar is green"}},
		},
		{
			note: "evidence: not-met — criteria matching — deferred to the follow-up",
			want: []model.EvidenceEntry{{Status: "not-met", Text: "criteria matching — deferred to the follow-up"}},
		},
		{
			// Multiple lines keep note order; a later em dash inside
			// the text is text, not a separator.
			note: "evidence: met — first\ncost: 2.5\nevidence: met — second — with a why",
			want: []model.EvidenceEntry{
				{Status: "met", Text: "first"},
				{Status: "met", Text: "second — with a why"},
			},
		},
		{
			// Space tolerance around the token and the separator (the
			// cost idiom: `cost:3` parses).
			note: "evidence:met—tight",
			want: []model.EvidenceEntry{{Status: "met", Text: "tight"}},
		},
		{
			// Trailing whitespace is trimmed, never part of the entry.
			note: "evidence: met — trailing  \t",
			want: []model.EvidenceEntry{{Status: "met", Text: "trailing"}},
		},
		{
			// A stray CR at the line end is trimmed (a CRLF note).
			note: "evidence: met — crlf\r",
			want: []model.EvidenceEntry{{Status: "met", Text: "crlf"}},
		},
	}
	for _, c := range ok {
		entries, malformed := parseEvidenceNote(c.note)
		if len(entries) != len(c.want) || len(malformed) != c.malform {
			t.Errorf("parseEvidenceNote(%q) = %d entries (%+v), %d malformed; want %d, %d",
				c.note, len(entries), entries, len(malformed), len(c.want), c.malform)
			continue
		}
		for i := range c.want {
			if entries[i] != c.want[i] {
				t.Errorf("parseEvidenceNote(%q) entry %d = %+v, want %+v", c.note, i, entries[i], c.want[i])
			}
		}
	}

	// Malformed attempts: the status token is present (the anchor) but
	// the shape breaks — flagged, never stored.
	bad := []string{
		"evidence: met",           // no separator, no text
		"evidence: met — ",        // separator, empty text
		"evidence: not-met —",     // em dash, no text
		"evidence: met foo — bar", // junk between the status and the separator
		"evidence: met - bar",     // a hyphen is not the em dash separator
	}
	for _, note := range bad {
		entries, malformed := parseEvidenceNote(note)
		if len(entries) != 0 || len(malformed) != 1 {
			t.Errorf("parseEvidenceNote(%q) = %d entries, %d malformed; want 0, 1", note, len(entries), len(malformed))
		}
	}

	// Tabs around the token and the separator are tolerated (the law's
	// space/tab classes).
	if entries, malformed := parseEvidenceNote("evidence: met\t—\tx"); len(entries) != 1 || entries[0].Text != "x" || len(malformed) != 0 {
		t.Errorf("tab-tolerant parse = %+v / %d malformed, want one entry x / none", entries, len(malformed))
	}

	// Prose: never an attempt (the closed vocabulary is the anchor).
	prose := []string{
		"",                         // no field
		"evidence: the fix landed", // no status token (the cost_test case)
		"the evidence: met — x",    // a mention, not line-anchored
		"Evidence: met — x",        // the token is lowercase
		"EVIDENCE: met — x",        // the token is lowercase
		"evidence: metfoo — x",     // no word boundary after the status
		"evidence: maybe — x",      // an unknown status is prose, not an attempt
		"evidence:metfoo",          // no word boundary
		"  evidence: met — x",      // not line-anchored (the pinned field is a line)
		"cost: 2.5",                // the other pinned field
	}
	for _, note := range prose {
		entries, malformed := parseEvidenceNote(note)
		if len(entries) != 0 || len(malformed) != 0 {
			t.Errorf("parseEvidenceNote(%q) = %d entries, %d malformed; want 0, 0 (prose)", note, len(entries), len(malformed))
		}
	}
}

// TestEvidenceFlagBody — the flag comment is deterministic and bounded
// (the mark law: the class first; quoted lines capped).
func TestEvidenceFlagBody(t *testing.T) {
	body := evidenceFlagBody([]string{"evidence: met", "evidence: met — "})
	if !strings.HasPrefix(body, "evidence: 2 malformed line(s)") {
		t.Errorf("flag body does not lead with the class: %q", body)
	}
	if !strings.Contains(body, "- evidence: met") {
		t.Errorf("flag body does not quote the offending line: %q", body)
	}
	// The quote cap: a long line is cut at the rune bound, and the
	// line count is capped with a "... and N more" tail.
	long := strings.Repeat("x", 500)
	body2 := evidenceFlagBody([]string{long})
	if !strings.Contains(body2, "...") {
		t.Errorf("long line not truncated: %q", body2)
	}
	many := make([]string, 8)
	for i := range many {
		many[i] = "evidence: met"
	}
	body3 := evidenceFlagBody(many)
	if !strings.Contains(body3, "... and 3 more") {
		t.Errorf("line-count cap missing: %q", body3)
	}
}

// TestEvidenceOnDone — the closing note is the evidence surface: a
// well-formed note stores the entries structured (in order); a note
// without evidence attempts is byte-for-byte the pre-feature world.
func TestEvidenceOnDone(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.add(t, "evidenced", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "ag1")

	e.done(t, key, "the fix landed\nevidence: met — the bar is green\nevidence: not-met — criteria matching — deferred to the follow-up", "ag1")
	task := e.task(t, key)
	if len(task.Evidence) != 2 {
		t.Fatalf("done stored %d evidence entries, want 2: %+v", len(task.Evidence), task.Evidence)
	}
	if task.Evidence[0].Status != model.EvidenceStatusMet || task.Evidence[0].Text != "the bar is green" {
		t.Fatalf("entry 0 = %+v, want met/the bar is green", task.Evidence[0])
	}
	if task.Evidence[1].Status != model.EvidenceStatusNotMet || task.Evidence[1].Text != "criteria matching — deferred to the follow-up" {
		t.Fatalf("entry 1 = %+v, want the not-met entry", task.Evidence[1])
	}
	// No malformed attempts — no flag comment.
	for _, c := range e.comments(t, key) {
		if strings.HasPrefix(c.Body, "evidence:") {
			t.Fatalf("well-formed note carries a flag comment: %q", c.Body)
		}
	}

	// The pre-feature world: a note without evidence attempts stores
	// nothing (the wire omits the field).
	key2 := e.add(t, "un evid", nil).Key
	e.move(t, key2, "ready", "", "setup")
	e.claim(t, "ag1")
	e.done(t, key2, "the fix landed, no evidence field", "ag1")
	if task2 := e.task(t, key2); task2.Evidence != nil {
		t.Fatalf("unreported row carries evidence %v, want nil", task2.Evidence)
	}
}

// TestEvidenceMalformedFlag — the flag-not-refuse law: the move lands
// over a malformed evidence line; the line is flagged (one
// board-actor comment naming it) and not stored.
func TestEvidenceMalformedFlag(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.add(t, "malformed evidence", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "ag1")

	// The move LANDS (flag-not-refuse — evidence is data, not a gate).
	e.done(t, key, "the fix landed\nevidence: met", "ag1")
	if task := e.task(t, key); task.Evidence != nil {
		t.Fatalf("malformed row carries evidence %v, want nil (flagged, not stored)", task.Evidence)
	}
	// The flag: one board-actor comment naming the offending line, and
	// the commented event behind it.
	var flags []model.Comment
	for _, c := range e.comments(t, key) {
		if strings.HasPrefix(c.Body, "evidence:") {
			flags = append(flags, c)
		}
	}
	if len(flags) != 1 {
		t.Fatalf("malformed note carries %d flag comments, want 1", len(flags))
	}
	if flags[0].Author != "board" {
		t.Fatalf("flag author = %q, want the board actor", flags[0].Author)
	}
	if !strings.Contains(flags[0].Body, "evidence: met") {
		t.Fatalf("flag body does not name the line: %q", flags[0].Body)
	}
	if flags[0].At != nil {
		t.Fatalf("flag comment carries a mention %v, want none (the flag is not a wake)", *flags[0].At)
	}
	found := false
	for _, ev := range e.events(t, 0) {
		if ev.Kind == model.EventCommented && ev.Actor == "board" {
			found = true
		}
	}
	if !found {
		t.Fatal("no commented event behind the flag")
	}

	// Mixed: the well-formed entries ARE stored (the shape invariant
	// holds — stored entries are always well-formed) and the malformed
	// line is flagged beside them.
	key2 := e.add(t, "mixed evidence", nil).Key
	e.move(t, key2, "ready", "", "setup")
	e.claim(t, "ag1")
	e.done(t, key2, "evidence: met — the bar is green\nevidence: met", "ag1")
	task2 := e.task(t, key2)
	if len(task2.Evidence) != 1 || task2.Evidence[0].Text != "the bar is green" {
		t.Fatalf("mixed note stored %+v, want the single well-formed entry", task2.Evidence)
	}
	mixedFlags := 0
	for _, c := range e.comments(t, key2) {
		if strings.HasPrefix(c.Body, "evidence:") {
			mixedFlags++
		}
	}
	if mixedFlags != 1 {
		t.Fatalf("mixed note carries %d flag comments, want 1", mixedFlags)
	}
}

// TestEvidenceHandoverIgnored — the handover note is NOT an evidence
// surface (the evidence belongs to the end verdict — the successor
// reports at done).
func TestEvidenceHandoverIgnored(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	e.register(t, "ag2") // the successor: a named agent
	key := e.add(t, "handed evidence", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "ag1")

	if _, err := e.core.Handover(e.ctx(), e.board, key, "ag2",
		"part done\nevidence: met — partial", nil, "ops"); err != nil {
		t.Fatalf("handover: %v", err)
	}
	if task := e.task(t, key); task.Evidence != nil {
		t.Fatalf("handover stored evidence %v, want nil (not an evidence surface)", task.Evidence)
	}
	for _, c := range e.comments(t, key) {
		if strings.HasPrefix(c.Body, "evidence:") {
			t.Fatalf("handover note flagged evidence, want silence: %q", c.Body)
		}
	}
	// The successor reports the evidence at done — it lands there.
	e.done(t, key, "finished\nevidence: met — the whole bar is green", "ag2")
	if task := e.task(t, key); len(task.Evidence) != 1 || task.Evidence[0].Text != "the whole bar is green" {
		t.Fatalf("done after handover stored %+v, want the single entry", task.Evidence)
	}
}

// TestEvidenceCostCoexist — the two pinned fields coexist on one note
// (the note is the evidence surface — one law, two fields).
func TestEvidenceCostCoexist(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.add(t, "costed and evidenced", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "ag1")

	e.done(t, key, "the fix landed\ncost: 12.5\nevidence: met — the bar is green", "ag1")
	task := e.task(t, key)
	if task.Cost == nil || *task.Cost != 12.5 {
		t.Fatalf("done cost = %v, want 12.5", task.Cost)
	}
	if len(task.Evidence) != 1 || task.Evidence[0].Text != "the bar is green" {
		t.Fatalf("done stored %+v, want the single entry", task.Evidence)
	}
}
