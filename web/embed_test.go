// SPDX-License-Identifier: AGPL-3.0-only

// embed_test.go — the embed pins (M12, LIA-154): the committed dist/
// is complete and non-trivial — the binary serves exactly what the
// repo ships, and a dropped or emptied build artifact fails here
// (before the page loads, not at the browser).
package web

import (
	"io"
	"testing"
)

func TestEmbedCarriesTheClient(t *testing.T) {
	entries, err := Assets.ReadDir("dist")
	if err != nil {
		t.Fatalf("read dist from the embed: %v", err)
	}
	want := map[string]bool{
		"main.js":            false,
		"api.js":             false,
		"moves.js":           false,
		"due.js":             false, // the due-chip helper (LIA-299)
		"config.js":          false, // the configuration view (M13, LIA-323)
		"remember.js":        false, // the token remember (M13, LIA-326)
		"admin.js":           false, // the admin/portal section (LIA-422)
		"detail.js":          false, // the task-detail view (LIA-422)
		"md.js":              false, // the description's markdown subset (LIA-865)
		"events.js":          false, // the event-row formatting (LIA-422)
		"feed.js":            false, // the live event feed + ticker (LIA-422)
		"rollups.js":         false, // the digest/report rollups view (LIA-443)
		"overview.js":        false, // the cross-board overview (LIA-453)
		"log.js":             false, // the activity-log browser (LIA-448)
		"timeline.js":        false, // the due/age timeline view (LIA-447)
		"flow.js":            false, // the Flow view — the workflow state machine (LIA-910)
		"attention.js":       false, // the attention view (LIA-563)
		"documents.js":       false, // the documents view (LIA-693)
		"a11y.js":            false, // the keyboard-access row helper (LIA-645)
		"board-window.js":    false, // the board window's lens (LIA-649)
		"board.js":           false, // the board view's display laws (LIA-650)
		"review-decision.js": false, // the card's decision line (the review-rules rollout, R1; LIA-724)
		"review-funnel.js":   false, // the review funnel's rendering (the review-rules rollout, R5; LIA-729)
		"why.js":             false, // the progression node graph (the review-rules rollout, R1)
		"palette.js":         false, // the command palette's typeahead law (LIA-956)
	}
	if len(entries) == 0 {
		t.Fatal("the embed carries no dist/ files at all")
	}
	for _, e := range entries {
		if e.IsDir() {
			t.Fatalf("unexpected directory %q in the embed (dist/ is flat)", e.Name())
		}
		f, err := Assets.Open("dist/" + e.Name())
		if err != nil {
			t.Fatalf("open dist/%s: %v", e.Name(), err)
		}
		b, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil {
			t.Fatalf("read dist/%s: %v", e.Name(), err)
		}
		if len(b) == 0 {
			t.Fatalf("embedded dist/%s is empty", e.Name())
		}
		if _, ok := want[e.Name()]; ok {
			want[e.Name()] = true
		} else {
			t.Errorf("unexpected embedded file dist/%s — the embed test and the CI drift-check must account for it", e.Name())
		}
	}
	for name := range want {
		if !want[name] {
			t.Fatalf("embedded dist/%s missing", name)
		}
	}
}
