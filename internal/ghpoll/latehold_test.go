// SPDX-License-Identifier: AGPL-3.0-only

// latehold_test.go — the poller's late-hold faces (M14, LIA-613): the
// no-auto label's two faces as the sweep sees them — the PR's GitHub
// labels and the row's board labels — reported as booleans. The
// poller applies its configured label name (the operator knob; the
// default "no-auto"); the engine reports only the booleans.
package ghpoll

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

const faceOpenLabelled = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10,"mergeable":true,"labels":[{"name":"no-auto"},{"name":"auto"}]}`
const faceOpenHold = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10,"mergeable":true,"labels":[{"name":"hold"}]}`

// redRuns keeps the policy's check-run gate red: the face tests need
// the PR to stay OPEN across sweeps (the default green stub would let
// the policy auto-merge it on the first pass).
const redRuns = `{"total_count":1,"check_runs":[{"name":"standing-bar","status":"completed","conclusion":"failure"}]}`

// U66 — the face booleans ride the open-PR sweep: absent on both
// faces until each face carries the label, then present.
func TestPollerFacesReport(t *testing.T) {
	e := newAutoEnv(t)
	e.crBody = redRuns

	// First sweep: the PR carries no no-auto label, the row none.
	e.sweep(t)
	f := e.fact(t)
	if f.State != model.PRStateOpen {
		t.Fatalf("fact state = %q, want open", f.State)
	}
	if f.NoAutoPRLabel || f.NoAutoRowLabel {
		t.Fatalf("first sweep faces: pr=%v row=%v, want both false", f.NoAutoPRLabel, f.NoAutoRowLabel)
	}

	// The PR face appears: the label on GitHub.
	e.prBody = faceOpenLabelled
	e.sweep(t)
	f = e.fact(t)
	if !f.NoAutoPRLabel {
		t.Fatalf("the PR face must be present after the label lands on GitHub: %+v", f)
	}
	if f.NoAutoRowLabel {
		t.Fatal("the row face is still absent: no board label on the row")
	}

	// The row face appears: the label on the board row.
	e.withNoAutoLabel(t)
	e.sweep(t)
	f = e.fact(t)
	if !f.NoAutoPRLabel || !f.NoAutoRowLabel {
		t.Fatalf("both faces must be present: pr=%v row=%v", f.NoAutoPRLabel, f.NoAutoRowLabel)
	}
}

// U67 — the label name is the operator's knob: a configured
// NoAutoLabel replaces the default (a PR labelled "no-auto" is not the
// face when the board runs "hold"; a PR labelled "hold" is).
func TestPollerFacesConfiguredLabel(t *testing.T) {
	e := newAutoEnv(t, func(c *Config) { c.NoAutoLabel = "hold" })
	e.crBody = redRuns

	// The default name is not the face on a configured board.
	e.prBody = faceOpenLabelled
	e.sweep(t)
	f := e.fact(t)
	if f.NoAutoPRLabel {
		t.Fatalf("the default label must not be the face when the board is configured for %q", "hold")
	}

	// The configured name is the face.
	e.prBody = faceOpenHold
	e.sweep(t)
	f = e.fact(t)
	if !f.NoAutoPRLabel {
		t.Fatalf("the configured label must be the face: %+v", f)
	}
}
