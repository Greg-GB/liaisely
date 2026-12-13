// SPDX-License-Identifier: AGPL-3.0-only

// trailer_test.go — the no-Co-authored-by-trailer law's fixtures (M13,
// LIA-553): the pattern is a git trailer line — the key at the start
// of a line, any case, plus a colon — not a prose mention.
package trailer

import "testing"

func wantHits(t *testing.T, messages map[string]string, want []Hit) {
	t.Helper()
	got := CheckMessages(messages)
	if len(got) != len(want) {
		t.Fatalf("hits = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("hit %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// The incident shape: the trailer at the tail of a squash-shaped
// message (the 2026-11-25 recurrence).
func TestCheckMessagesCommitTrailer(t *testing.T) {
	msgs := map[string]string{
		"e941aa9": "board page: one button system (LIA-536) (#350)\n\n" +
			"- .btn base + .primary + .ghost\n\n" +
			"Co-authored-by: Hermes Agent <hermes@local>\n",
		"body": "board page: one button system (LIA-536)\n\nplain body\n",
	}
	wantHits(t, msgs, []Hit{{Source: "e941aa9", Line: "Co-authored-by: Hermes Agent <hermes@local>"}})

	// git's canonical spelling and the lowercase variant are the same
	// law.
	wantHits(t,
		map[string]string{"sha1": "Co-Authored-By: Someone <s@l>\n"},
		[]Hit{{Source: "sha1", Line: "Co-Authored-By: Someone <s@l>"}})
	wantHits(t,
		map[string]string{"sha2": "co-authored-by: someone\n"},
		[]Hit{{Source: "sha2", Line: "co-authored-by: someone"}})

	// A bare key with no value is still a trailer line.
	wantHits(t,
		map[string]string{"sha3": "work\n\nCo-authored-by:\n"},
		[]Hit{{Source: "sha3", Line: "Co-authored-by:"}})
}

// The body is the squash commit's message: a trailer there is the
// hit the 2026-11-25 recurrence was.
func TestCheckMessagesBodyTrailer(t *testing.T) {
	msgs := map[string]string{
		"aaa":  "clean commit\n",
		"bbb":  "another clean commit\n",
		"body": "title\n\nbody text\n\nCo-authored-by: Someone <s@l>\n",
	}
	wantHits(t, msgs, []Hit{{Source: "body", Line: "Co-authored-by: Someone <s@l>"}})
}

// A prose mention of the key (discussing the law) is not a trailer:
// the line does not start with the key + colon.
func TestCheckMessagesProseIsNotATrailer(t *testing.T) {
	wantHits(t, map[string]string{
		"sha": "docs: name the law\n\nthe rule says no Co-authored-by line in PR bodies\n" +
			"see the AGENTS.md section 'No Co-authored-by trailers'\n",
		"body": "title\n\nwe fixed the Co-authored-by leak in the scope check\n",
	}, nil)

	// Blockquoted or indented: git does not parse it as a trailer.
	wantHits(t, map[string]string{
		"sha": "work\n\n> Co-authored-by: Someone <s@l>\n  Co-authored-by: Someone <s@l>\n",
	}, nil)
}

// The order is stable (sources sorted, line order within a source) and
// a repeated trailer line is one hit, not two.
func TestCheckMessagesOrderAndDedup(t *testing.T) {
	msgs := map[string]string{
		"zzz": "work\n\nCo-authored-by: Second <s@l>\nCo-authored-by: First <f@l>\n",
		"aaa": "work\n\nCo-authored-by: First <f@l>\nCo-authored-by: First <f@l>\nCo-authored-by: Zero <z@l>\n",
	}
	wantHits(t, msgs, []Hit{
		{Source: "aaa", Line: "Co-authored-by: First <f@l>"},
		{Source: "aaa", Line: "Co-authored-by: Zero <z@l>"},
		{Source: "zzz", Line: "Co-authored-by: Second <s@l>"},
		{Source: "zzz", Line: "Co-authored-by: First <f@l>"},
	})
}
