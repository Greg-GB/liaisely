// SPDX-License-Identifier: AGPL-3.0-only

// property_evidence_test.go — the property pin for the structured
// done-evidence shape law (the evidence feature). The case pins in
// evidence_test.go cover the shapes already thought of; the property
// here covers the input space a bounded random walk explores, and it
// FAILS on any note that breaks the invariant, whatever the shape.
//
// The invariant pinned (the engine law it cites — evidence.go's
// package doc, the flag-not-refuse policy):
//
//	STORED EVIDENCE IS ALWAYS WELL-FORMED. Whatever note the walk
//	produces, after the move lands:
//	  1. every stored entry carries a legal status (the closed
//	     vocabulary — model.ValidEvidenceStatus) and non-empty text
//	     with no trailing whitespace;
//	  2. the stored entries are EXACTLY the note's well-formed
//	     evidence lines, in note order (a malformed attempt is never
//	     stored; a prose line is never stored);
//	  3. the flag law is exact: the row carries exactly one flag
//	     comment iff the note contained at least one malformed
//	     attempt — and none otherwise;
//	  4. the parse is pure: the same note parses to the same result.
//
// The oracle is the GENERATOR's own labels (each fragment is emitted
// with its class: well-formed / malformed-attempt / prose) — the test
// never re-implements the parser, so the check is independent of the
// engine's regexes.
//
// Seeded (a fixed seed: a failure reproduces) and bounded (a bounded
// number of walks over real done moves on a temp-dir store: the suite
// stays inside the bar's budget). Stdlib-only (the property-pin
// convention).
package logic

import (
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// evidenceFragment is one generated line with its class label (the
// test-side oracle): well = well-formed evidence (with the expected
// stored text — the independent oracle), bad = a malformed attempt
// (flagged, never stored), prose = never an attempt.
type evidenceFragment struct {
	line  string
	class string // "well" | "bad" | "prose"
	want  string // for "well": the expected stored text
}

var evidenceFragmentPool = []evidenceFragment{
	// Well-formed entries (the shape law satisfied).
	{line: "evidence: met — the bar is green", class: "well", want: "the bar is green"},
	{line: "evidence: not-met — criteria matching — deferred", class: "well", want: "criteria matching — deferred"},
	{line: "evidence:met—tight", class: "well", want: "tight"},
	{line: "evidence: met — text with an em dash — inside", class: "well", want: "text with an em dash — inside"},
	{line: "evidence: not-met — partial — the parser half landed", class: "well", want: "partial — the parser half landed"},
	{line: "evidence: met — trailing spaces  \t", class: "well", want: "trailing spaces"},
	// Malformed attempts (the status token present — the anchor — but
	// the shape breaks): flagged, never stored.
	{line: "evidence: met", class: "bad"},
	{line: "evidence: not-met —", class: "bad"},
	{line: "evidence: met — ", class: "bad"},
	{line: "evidence: met foo — bar", class: "bad"},
	{line: "evidence: met - bar", class: "bad"},
	{line: "evidence: not-met — ", class: "bad"},
	// Prose (never an attempt — the closed vocabulary is the anchor).
	{line: "evidence: the fix landed", class: "prose"},
	{line: "the evidence: met — x", class: "prose"},
	{line: "Evidence: met — x", class: "prose"},
	{line: "evidence: metfoo — x", class: "prose"},
	{line: "evidence: maybe — x", class: "prose"},
	{line: "  evidence: met — x", class: "prose"},
	{line: "cost: 2.5", class: "prose"},
	{line: "thanks, all green", class: "prose"},
	{line: "", class: "prose"},
}

// TestPropertyEvidenceShape — the shape invariant over a bounded
// random walk of real closing moves (the law: see the file doc).
func TestPropertyEvidenceShape(t *testing.T) {
	rng := rand.New(rand.NewSource(20261231)) // fixed seed: a failure reproduces
	e := newEnv(t, longTTLWorkflow())

	const walks = 60
	for i := range walks {
		// Generate the note: 1..6 fragments joined by newlines; the
		// generator keeps its own oracle (well-formed texts in note
		// order + the malformed-attempt count).
		var lines []string
		var wantTexts []string
		wantMalformed := 0
		n := 1 + rng.Intn(6)
		for range n {
			f := evidenceFragmentPool[rng.Intn(len(evidenceFragmentPool))]
			lines = append(lines, f.line)
			switch f.class {
			case "well":
				wantTexts = append(wantTexts, f.want)
			case "bad":
				wantMalformed++
			}
		}
		note := strings.Join(lines, "\n")

		// The walk: a fresh row through the legal operations to the
		// closing move (create → ready → claim → done).
		key := e.add(t, fmt.Sprintf("prop evidence %d", i), nil).Key
		e.move(t, key, "ready", "", "setup")
		e.claim(t, "ag1")
		e.done(t, key, note, "ag1")

		task := e.task(t, key)

		// Invariant 1: stored evidence is ALWAYS well-formed.
		for j, ent := range task.Evidence {
			if !model.ValidEvidenceStatus(ent.Status) {
				t.Fatalf("walk %d: stored entry %d carries illegal status %q (note %q)", i, j, ent.Status, note)
			}
			if ent.Text == "" {
				t.Fatalf("walk %d: stored entry %d carries empty text (note %q)", i, j, note)
			}
			if trimmed := strings.TrimRight(ent.Text, " \t\r"); trimmed != ent.Text {
				t.Fatalf("walk %d: stored entry %d carries trailing whitespace %q (note %q)", i, j, ent.Text, note)
			}
		}

		// Invariant 2: stored == the note's well-formed lines, in order.
		var gotTexts []string
		for _, ent := range task.Evidence {
			gotTexts = append(gotTexts, ent.Text)
		}
		if !reflect.DeepEqual(gotTexts, wantTexts) {
			t.Fatalf("walk %d: stored texts %v, want %v (note %q)", i, gotTexts, wantTexts, note)
		}

		// Invariant 3: the flag law is exact — one flag comment iff a
		// malformed attempt was present, none otherwise.
		flags := 0
		for _, c := range e.comments(t, key) {
			if strings.HasPrefix(c.Body, "evidence:") {
				flags++
			}
		}
		wantFlags := 0
		if wantMalformed > 0 {
			wantFlags = 1
		}
		if flags != wantFlags {
			t.Fatalf("walk %d: %d flag comments, want %d (note %q)", i, flags, wantFlags, note)
		}

		// Invariant 4: the parse is pure.
		a1, m1 := parseEvidenceNote(note)
		a2, m2 := parseEvidenceNote(note)
		if !reflect.DeepEqual(a1, a2) || !reflect.DeepEqual(m1, m2) {
			t.Fatalf("walk %d: parse is not pure for note %q", i, note)
		}
	}
}
