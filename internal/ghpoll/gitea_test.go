// SPDX-License-Identifier: AGPL-3.0-only

// gitea_test.go — the Gitea client's pins (LIA-1453 skeleton): the
// field mapping over the LIVE-verified PR shape (the mirror's first PR's
// merged JSON, 2026-12-31), the open-PR face, the auth-scheme law
// (Gitea's "token", not GitHub's Bearer), and the classification law
// (the GitHub client's, byte-for-byte).
package ghpoll

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// mergedGiteaBody is the mirror's first PR's live-verified merged shape (the
// fields the fact path reads; the instance's full JSON carries far
// more — head.repo alone dwarfs this).
const mergedGiteaBody = `{"number":1,"index":1,"state":"closed","merged":true,"merged_at":"2026-12-31T12:46:37-05:00","merge_commit_sha":"d09bdf675893f537476316efacd1dbf83173ac23","head":{"sha":"ef8814f1e5bac73cd10e36b628e31ffbdc5f34f6"},"labels":[{"name":"no-auto"}],"body":"task LIA-1443","updated_at":"2026-12-31T17:46:38Z","changed_files":7,"mergeable":false}`

// openGiteaBody is the open face (the fields a zero-state read carries).
const openGiteaBody = `{"number":2,"index":2,"state":"open","merged":false,"merged_at":null,"merge_commit_sha":"","head":{"sha":"abc1234"},"labels":[],"body":"task LIA-9","updated_at":"2026-12-31T18:00:00Z","changed_files":1,"mergeable":true}`

// giteaStub is one stub Gitea instance: every GET answers (code, body),
// the first request's path + Authorization header are captured for the
// scheme law.
func giteaStub(t *testing.T, code int, body string) (*GiteaClient, *atomic.Value) {
	t.Helper()
	var seen atomic.Value // stores "METHOD path | auth header"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Method + " " + r.URL.Path + " | " + r.Header.Get("Authorization"))
		w.Header().Set("X-RateLimit-Remaining", "5000")
		w.WriteHeader(code)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return &GiteaClient{BaseURL: srv.URL, Token: "tok", UserAgent: "liaisely-test", HTTP: srv.Client()}, &seen
}

// The merged face: the live-verified Gitea shape maps onto the SAME
// *Pull the GitHub client produces (the fact path's premise — check()
// needs no second observation path).
func TestGiteaClientGetPullMerged(t *testing.T) {
	c, seen := giteaStub(t, http.StatusOK, mergedGiteaBody)
	pull, rate, err := c.GetPull(context.Background(), "o/r", 1)
	if err != nil {
		t.Fatalf("GetPull: %v", err)
	}
	if pull.Number != 1 || pull.State != "closed" || !pull.Merged {
		t.Fatalf("pull: %+v", pull)
	}
	if pull.MergeSHA != "d09bdf675893f537476316efacd1dbf83173ac23" {
		t.Fatalf("merge sha: %q", pull.MergeSHA)
	}
	if pull.MergedAt == nil || pull.MergedAt.Year() != 2026 || pull.MergedAt.Month() != 12 || pull.MergedAt.Day() != 31 {
		t.Fatalf("merged_at: %v", pull.MergedAt)
	}
	if pull.HeadSHA != "ef8814f1e5bac73cd10e36b628e31ffbdc5f34f6" {
		t.Fatalf("head sha: %q", pull.HeadSHA)
	}
	if pull.Body != "task LIA-1443" || len(pull.Labels) != 1 || pull.Labels[0] != "no-auto" {
		t.Fatalf("body/labels: %q %+v", pull.Body, pull.Labels)
	}
	if pull.ChangedFiles != 7 || pull.Mergeable == nil || *pull.Mergeable {
		t.Fatalf("changed_files/mergeable: %d %v", pull.ChangedFiles, pull.Mergeable)
	}
	if rate.Remaining != 5000 {
		t.Fatalf("rate: %+v", rate)
	}
	// The scheme law: Gitea's "token" auth + the /api/v1 path.
	got, _ := seen.Load().(string)
	if got != "GET /api/v1/repos/o/r/pulls/1 | token tok" {
		t.Fatalf("request: %q", got)
	}
}

// The open face: state open, no merge evidence, head sha present (the
// late-hold + check-runs faces read it).
func TestGiteaClientGetPullOpen(t *testing.T) {
	c, _ := giteaStub(t, http.StatusOK, openGiteaBody)
	pull, _, err := c.GetPull(context.Background(), "o/r", 2)
	if err != nil {
		t.Fatalf("GetPull: %v", err)
	}
	if pull.State != "open" || pull.Merged || pull.MergedAt != nil || pull.MergeSHA != "" {
		t.Fatalf("pull: %+v", pull)
	}
	if pull.HeadSHA != "abc1234" {
		t.Fatalf("head sha: %q", pull.HeadSHA)
	}
}

// The classification law, byte-for-byte the GitHub client's: 404
// not-found (mapping drift), 401 unauthorized, 5xx unreachable — a
// class, never the message.
func TestGiteaClientClasses(t *testing.T) {
	cases := []struct {
		code int
		want string
	}{
		{http.StatusNotFound, model.PRErrorNotFound},
		{http.StatusUnauthorized, model.PRErrorUnauthorized},
		{http.StatusInternalServerError, model.PRErrorUnreachable},
	}
	for _, c := range cases {
		client, _ := giteaStub(t, c.code, `{"message":"boom"}`)
		_, _, err := client.GetPull(context.Background(), "o/r", 9)
		pe := IsPollError(err)
		if pe == nil || pe.Class != c.want {
			t.Fatalf("code %d: err %v (class %v), want %s", c.code, err, pe, c.want)
		}
	}
}

// --- layer 2 (LIA-1453, LIA-1449 layer 2): the host->forge RESOLUTION
// boundary and the sweep's Gitea observation path (pi's design read,
// the forge-law thread): a foreign-forge ref is observed ONLY
// when its URL's host(:port) names the configured Gitea endpoint; the
// fact carries the Gitea repo (pi's note 2); a Gitea failure steers
// NOTHING; the merge act never rides this path (Policy.consider()
// skips every foreign ref — the merge act is GitHub-only by
// construction).

// TestGiteaObsTarget pins the resolution boundary itself: host(:port)
// equality with port normalization (an absent port equals the scheme's
// default), the host case-insensitive, the repo read from the URL path.
// ok=false — the caller falls to the layer-1 skip: a non-matching
// foreign host (a random gitlab.com is NEVER queried through a Gitea
// client), a github.com URL (the host classification stays
// authoritative), a URL naming no repo shape, the ssh remote form (not
// an API endpoint), or an unparseable/empty endpoint.
func TestGiteaObsTarget(t *testing.T) {
	cases := []struct {
		name string
		base string
		url  string
		want string
		ok   bool
	}{
		{"exact host:port", "http://gitea.example.com:3000", "http://gitea.example.com:3000/o/r/pulls/1", "o/r", true},
		{"explicit port equals scheme default (http 80)", "http://forge.example", "http://forge.example:80/o/r/pulls/1", "o/r", true},
		{"explicit port equals scheme default (https 443)", "https://forge.example", "https://forge.example:443/o/r/pull/2", "o/r", true},
		{"trailing slash on the base", "http://forge.example:3000/", "http://forge.example:3000/o/r/pulls/1", "o/r", true},
		{"host case-insensitive", "http://Forge.Example:3000", "http://forge.example:3000/o/r/pulls/1", "o/r", true},
		{"port mismatch", "http://forge.example:3000", "http://forge.example:3001/o/r/pulls/1", "", false},
		{"scheme defaults differ (http 80 vs https 443)", "http://forge.example", "https://forge.example/o/r/pulls/1", "", false},
		{"non-matching foreign host", "http://gitea.example.com:3000", "http://gitlab.com/x/y/pull/1", "", false},
		{"github.com is never the Gitea client's", "http://forge.example:3000", "https://github.com/o/r/pull/5", "", false},
		{"bare host names no repo", "http://gitea.example.com:3000", "http://gitea.example.com:3000", "", false},
		{"one-segment path names no repo", "http://forge.example:3000", "http://forge.example:3000/only", "", false},
		{"ssh remote is not an API endpoint", "http://gitea.example.com:3000", "git@gitea.example.com:o/r.git", "", false},
		{"empty base", "", "http://forge.example:3000/o/r/pulls/1", "", false},
		{"unparseable url", "http://forge.example:3000", "http://%nope", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := giteaObsTarget(c.base, c.url)
			if got != c.want || ok != c.ok {
				t.Fatalf("giteaObsTarget(%q, %q) = (%q, %v), want (%q, %v)", c.base, c.url, got, ok, c.want, c.ok)
			}
		})
	}
}

// giteaServer is one counting stub Gitea instance: every GET's path +
// auth header is captured (the scheme law at the sweep level), and
// (code, body) answers.
func giteaServer(t *testing.T, code int, body string) (*httptest.Server, *atomic.Int64, *atomic.Value) {
	t.Helper()
	var hits atomic.Int64
	var seen atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		seen.Store(r.Method + " " + r.URL.Path + " | " + r.Header.Get("Authorization"))
		w.Header().Set("X-RateLimit-Remaining", "5000")
		w.WriteHeader(code)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits, &seen
}

// attachGitea wires the layer-2 observation: the poller's client points
// at a counting stub GitHub (e.hits catches ANY query — the matched
// forge must observe through Gitea, never GitHub), and the Gitea config
// names the stub endpoint.
func (e *penv) attachGitea(t *testing.T, giteaURL string, handle func(w http.ResponseWriter, r *http.Request)) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.hits.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "5000")
		handle(w, r)
	}))
	t.Cleanup(srv.Close)
	e.gh = srv.URL
	e.p = New(Config{Token: "tok", Repo: "acme/aaa", BaseURL: e.gh,
		Interval: time.Minute, Fast: time.Second,
		GiteaBaseURL: giteaURL, GiteaToken: "gitea-tok"}, e.db, e.core, discardLog())
}

// The sweep's refs over the stub Gitea (numbered to the row's ref 42;
// the same live-verified shapes as the client pins above).
const (
	giteaMerged42Body = `{"number":42,"index":42,"state":"closed","merged":true,"merged_at":"2026-12-31T17:46:37Z","merge_commit_sha":"d09bdf675893f537476316efacd1dbf83173ac23","head":{"sha":"ef8814f1e5bac73cd10e36b628e31ffbdc5f34f6"},"labels":[],"body":"task LIA-1443","updated_at":"2026-12-31T17:46:38Z","changed_files":7,"mergeable":false}`
	giteaOpen42Body   = `{"number":42,"index":42,"state":"open","merged":false,"merged_at":null,"merge_commit_sha":"","head":{"sha":"abc1234"},"labels":[{"name":"no-auto"}],"body":"task LIA-9","updated_at":"2026-12-31T18:00:00Z","changed_files":1,"mergeable":true}`
	giteaClosed42Body = `{"number":42,"index":42,"state":"closed","merged":false,"merged_at":null,"merge_commit_sha":"","head":{"sha":"abc1234"},"labels":[],"body":"","updated_at":"2026-12-31T18:00:00Z","changed_files":1,"mergeable":false}`
	giteaNoEvidence   = `{"number":42,"index":42,"state":"closed","merged":true,"merged_at":null,"merge_commit_sha":"","head":{"sha":"abc1234"},"labels":[],"body":"","updated_at":"2026-12-31T18:00:00Z","changed_files":1,"mergeable":false}`
)

// The matched-forge observation, end to end (the LIA-1453 acceptance):
// an artifact URL on the CONFIGURED forge is observed through the Gitea
// client — ONE Gitea GET, ZERO GitHub hits — and the fact carries the
// merged evidence AND the Gitea repo (pi's note 2: the forge explicit
// on the fact, distinguishable from a same-numbered GitHub fact).
func TestGiteaSweepObservesMatchedForge(t *testing.T) {
	e := newPenvBase(t)
	gsrv, giteaHits, seen := giteaServer(t, http.StatusOK, giteaMerged42Body)
	e.patchArtifactURL(t, "42", gsrv.URL+"/o/r/pulls/42")
	e.attachGitea(t, gsrv.URL, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, openBody) // a GitHub query here would be answered — e.hits catches it
	})
	e.p.sweep(e.ctx)

	if e.hits.Load() != 0 {
		t.Fatalf("github hits = %d, want 0 (the matched forge observes through Gitea, never GitHub)", e.hits.Load())
	}
	if giteaHits.Load() != 1 {
		t.Fatalf("gitea hits = %d, want 1", giteaHits.Load())
	}
	if got, _ := seen.Load().(string); got != "GET /api/v1/repos/o/r/pulls/42 | token gitea-tok" {
		t.Fatalf("gitea request: %q", got)
	}
	rows := e.facts(t)
	if len(rows) != 1 {
		t.Fatalf("facts = %d rows, want 1", len(rows))
	}
	r := rows[0]
	if r.State != model.PRStateMerged || r.MergeCommit != "d09bdf675893f537476316efacd1dbf83173ac23" ||
		r.MergedAt == nil || r.ReportedBy != model.PollerActor || r.ErrorClass != "" {
		t.Fatalf("fact row: %+v", r)
	}
	if r.Repo != "o/r" {
		t.Fatalf("fact repo = %q, want %q (pi's note 2: the forge explicit on the fact)", r.Repo, "o/r")
	}
	if evs := e.prFactEvents(t); len(evs) != 1 {
		t.Fatalf("pr-fact events = %d, want 1", len(evs))
	}
	// The liveness law: the Gitea observation is not a GitHub poll —
	// the last-success stamp stays the GitHub poller's (zero here).
	if !e.p.LastSuccess().IsZero() {
		t.Fatalf("lastSuccess = %v, want zero (a Gitea observation never stamps the GitHub liveness)", e.p.LastSuccess())
	}
}

// The host-mismatch skip (the boundary's other half): a foreign URL on
// a DIFFERENT host than the configured forge is never queried through
// the Gitea client — the ref takes the layer-1 skip byte-for-byte
// (zero hits anywhere, no fact, no event, no interval steer).
func TestGiteaSweepHostMismatchSkips(t *testing.T) {
	e := newPenvBase(t)
	gsrv, giteaHits, _ := giteaServer(t, http.StatusOK, giteaMerged42Body)
	e.patchArtifactURL(t, "7", "http://gitlab.example.com/foo/bar/pulls/7")
	e.attachGitea(t, gsrv.URL, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, openBody)
	})
	e.p.sweep(e.ctx)

	if giteaHits.Load() != 0 || e.hits.Load() != 0 {
		t.Fatalf("hits: gitea %d, github %d — want 0/0 (a non-matching foreign host is never queried through a Gitea client)",
			giteaHits.Load(), e.hits.Load())
	}
	if rows := e.facts(t); len(rows) != 0 {
		t.Fatalf("facts = %+v, want none (the layer-1 skip writes nothing)", rows)
	}
	if evs := e.prFactEvents(t); len(evs) != 0 {
		t.Fatalf("pr-fact events = %d, want 0", len(evs))
	}
	if e.p.Interval() != time.Minute {
		t.Fatalf("interval = %v, want %v (the skip steers nothing)", e.p.Interval(), time.Minute)
	}
}

// The open face: state open, the late-hold label faces as THIS sweep
// sees them (M14, LIA-613, mirrored from check()), and the forge stamp.
func TestGiteaSweepOpenCarriesFaces(t *testing.T) {
	e := newPenvBase(t)
	gsrv, _, _ := giteaServer(t, http.StatusOK, giteaOpen42Body)
	e.patchArtifactURL(t, "42", gsrv.URL+"/o/r/pulls/42")
	e.attachGitea(t, gsrv.URL, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, openBody)
	})
	e.p.sweep(e.ctx)

	rows := e.facts(t)
	if len(rows) != 1 {
		t.Fatalf("facts = %d rows, want 1", len(rows))
	}
	r := rows[0]
	if r.State != model.PRStateOpen || r.Repo != "o/r" || r.MergeCommit != "" || r.MergedAt != nil {
		t.Fatalf("fact row: %+v", r)
	}
	// The PR's label is present on this read; the row carries none.
	if !r.NoAutoPRLabel || r.NoAutoRowLabel {
		t.Fatalf("label faces: pr=%v row=%v, want true/false", r.NoAutoPRLabel, r.NoAutoRowLabel)
	}
}

// The closed face: state closed, not merged — the default branch of
// the observation switch.
func TestGiteaSweepClosedPR(t *testing.T) {
	e := newPenvBase(t)
	gsrv, _, _ := giteaServer(t, http.StatusOK, giteaClosed42Body)
	e.patchArtifactURL(t, "42", gsrv.URL+"/o/r/pulls/42")
	e.attachGitea(t, gsrv.URL, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, openBody)
	})
	e.p.sweep(e.ctx)

	rows := e.facts(t)
	if len(rows) != 1 {
		t.Fatalf("facts = %d rows, want 1", len(rows))
	}
	r := rows[0]
	if r.State != model.PRStateClosed || r.Repo != "o/r" || r.MergeCommit != "" || r.MergedAt != nil {
		t.Fatalf("fact row: %+v", r)
	}
}

// The merged-evidence law (check()'s, mirrored): a merged PR WITHOUT
// the evidence reports NOTHING — guessing the evidence is exactly what
// the engine must not do (no row, no event).
func TestGiteaSweepMergedWithoutEvidenceReportsNothing(t *testing.T) {
	e := newPenvBase(t)
	gsrv, _, _ := giteaServer(t, http.StatusOK, giteaNoEvidence)
	e.patchArtifactURL(t, "42", gsrv.URL+"/o/r/pulls/42")
	e.attachGitea(t, gsrv.URL, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, openBody)
	})
	e.p.sweep(e.ctx)

	if rows := e.facts(t); len(rows) != 0 {
		t.Fatalf("facts = %+v, want none (a merged observation without the evidence reports nothing)", rows)
	}
	if evs := e.prFactEvents(t); len(evs) != 0 {
		t.Fatalf("pr-fact events = %d, want 0", len(evs))
	}
}

// The error path + the no-steer law: a Gitea failure lands as the
// error observation (the class law), never a wake — and it steers
// NOTHING: the interval stays the GitHub config's and the liveness
// stamp stays the GitHub poller's (a Gitea outage must not slow
// GitHub polling, design §5).
func TestGiteaSweepErrorObservationSteersNothing(t *testing.T) {
	e := newPenvBase(t)
	gsrv, _, _ := giteaServer(t, http.StatusInternalServerError, `{"message":"boom"}`)
	e.patchArtifactURL(t, "42", gsrv.URL+"/o/r/pulls/42")
	e.attachGitea(t, gsrv.URL, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, openBody)
	})
	e.p.sweep(e.ctx)

	rows := e.facts(t)
	if len(rows) != 1 {
		t.Fatalf("facts = %d rows, want 1 (the error observation row)", len(rows))
	}
	r := rows[0]
	if r.State != "" || r.ErrorClass != model.PRErrorUnreachable {
		t.Fatalf("fact row: %+v", r)
	}
	if r.Repo != "" {
		t.Fatalf("an error observation carries no forge stamp: %+v", r)
	}
	if evs := e.prFactEvents(t); len(evs) != 0 {
		t.Fatalf("pr-fact events = %d, want 0 (an error observation never wakes)", len(evs))
	}
	if e.p.Interval() != time.Minute {
		t.Fatalf("interval = %v, want %v (a Gitea failure must not steer the GitHub sweep)", e.p.Interval(), time.Minute)
	}
	if !e.p.LastSuccess().IsZero() {
		t.Fatalf("lastSuccess = %v, want zero (the liveness stamp stays the GitHub poller's)", e.p.LastSuccess())
	}
}
