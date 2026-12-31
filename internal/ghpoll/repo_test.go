// SPDX-License-Identifier: AGPL-3.0-only

// repo_test.go — the forge law's pins (LIA-1449): the URL classifier
// (a github.com PR URL names its repo; a foreign host's repo-naming
// URL is skipped; an unclaimed URL falls through — the LIA-1034
// precedence stands), and the routing end-to-end over the stub GitHub:
// a foreign forge's ref queries NOTHING and writes NO fact (the
// per-forge numbering collision stays closed), a github.com URL
// artifact observes as before (the skip is the foreign forge's alone).
package ghpoll

import (
	"io"
	"net/http"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// TestResolveRepoForgeLaw pins resolveRepo's three-way outcome over the
// URL shapes the deployment actually carries (the LIA-1443 evidence's
// Gitea mirror URL, the acta convention's pulls/N shape, the ssh remote
// shape, the github.com shapes, and the unclaimed URLs the fall-through
// law governs).
func TestResolveRepoForgeLaw(t *testing.T) {
	log := discardLog()
	cases := []struct {
		name    string
		url     string
		binding string
		want    string
		foreign bool
	}{
		{"github pr url names its repo", "https://github.com/o/r/pull/5", "b/r", "o/r", false},
		{"github www shape", "https://www.github.com/o/r/pull/5", "", "o/r", false},
		{"gitea mirror url (the LIA-1443 shape) is foreign", "http://gitea.example.com:3000/greg/liaisely/pulls/1", "Greg-GB/liaisely", "", true},
		{"gitea repo-root url is foreign", "http://gitea.example.com:3000/greg/liaisely", "Greg-GB/liaisely", "", true},
		{"gitea ssh remote is foreign", "git@gitea.example.com:greg/liaisely.git", "Greg-GB/liaisely", "", true},
		{"github enterprise host is foreign (the client cannot reach it)", "https://git.example.com/o/r/pull/2", "b/r", "", true},
		{"bare foreign host names no repo — falls through", "http://gitea.example.com:3000", "b/r", "b/r", false},
		{"github repo-root url falls through (unchanged law)", "https://github.com/o/r", "b/r", "b/r", false},
		{"github ssh remote falls through (unchanged law)", "git@github.com:o/r.git", "b/r", "b/r", false},
		{"no url: the board binding", "", "b/r", "b/r", false},
		{"no url, no binding: the configured repo", "", "", "cfg", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, foreign := resolveRepo("cfg", store.PRArtifactRef{
				Board: "t", Task: "LIA-1", PR: "1", URL: c.url, BoardRepo: c.binding,
			}, log)
			if got != c.want || foreign != c.foreign {
				t.Fatalf("resolveRepo(url=%q, binding=%q) = (%q, foreign=%v), want (%q, %v)",
					c.url, c.binding, got, foreign, c.want, c.foreign)
			}
		})
	}
}

// TestForeignForgeRefSkipsObservation is the acceptance's corrective
// pin (LIA-1449): a kind-pr artifact whose URL names a Gitea mirror is
// SKIPPED — the stub GitHub is never queried (a same-numbered GitHub
// PR must never answer for the row) and no fact, event, or error row is
// written (the skip is by design, not a failure).
func TestForeignForgeRefSkipsObservation(t *testing.T) {
	e := newPenvBase(t)
	e.patchArtifactURL(t, "1", "http://gitea.example.com:3000/greg/liaisely/pulls/1")
	e.attach(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, openBody) // a query here would be answered — the hits counter catches it
	})
	e.p.sweep(e.ctx)

	if e.hits.Load() != 0 {
		t.Fatalf("hits = %d, want 0 (a foreign forge's ref must never query GitHub)", e.hits.Load())
	}
	if rows := e.facts(t); len(rows) != 0 {
		t.Fatalf("facts = %d rows, want 0 (no observation, error or state)", len(rows))
	}
	if evs := e.prFactEvents(t); len(evs) != 0 {
		t.Fatalf("pr-fact events = %d, want 0", len(evs))
	}
}

// TestGitHubForgeRefStillObserved is the other face: the SAME stub +
// row shape with a github.com URL artifact — the observation runs (the
// skip is the foreign forge's alone, never a blanket poller off).
func TestGitHubForgeRefStillObserved(t *testing.T) {
	e := newPenvBase(t)
	e.patchArtifactURL(t, "42", "https://github.com/o/r/pull/42")
	e.attach(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, openBody)
	})
	e.p.sweep(e.ctx)

	if e.hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", e.hits.Load())
	}
	rows := e.facts(t)
	if len(rows) != 1 || rows[0].State != model.PRStateOpen {
		t.Fatalf("facts: %+v", rows)
	}
}
