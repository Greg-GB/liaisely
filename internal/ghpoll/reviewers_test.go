// SPDX-License-Identifier: AGPL-3.0-only

// reviewers_test.go — the forge-side review request on the wire (LIA-1475):
// the clients parse the PR's requested_reviewers (the forge logins),
// nil-vs-empty preserved (absent = not observed; an empty array =
// observed, no reviewers), blank logins dropped — and the sweep carries
// the set end to end: the open-state report moves the fact's dedupe
// anchor, and each newly added registered board agent wakes exactly
// once (the EventMentioned shape), a re-poll without a change wakes
// nothing, and a removal followed by a re-request re-arms.
package ghpoll

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// --- the client parse law: nil-vs-empty preserved, logins read -------

func TestGiteaClientGetPullRequestedReviewers(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantNil bool
		want    []string
	}{
		{
			name: "logins",
			body: `{"number":1,"state":"open","requested_reviewers":[{"login":"opencode"},{"login":"hermes"}]}`,
			want: []string{"opencode", "hermes"},
		},
		{
			name: "empty is an observed empty set",
			body: `{"number":1,"state":"open","requested_reviewers":[]}`,
			want: []string{},
		},
		{
			name:    "absent is the not-observed signal",
			body:    `{"number":1,"state":"open"}`,
			wantNil: true,
		},
		{
			name: "a blank login drops",
			body: `{"number":1,"state":"open","requested_reviewers":[{"login":""},{"login":"opencode"}]}`,
			want: []string{"opencode"},
		},
	}
	for _, tc := range cases {
		c, _ := giteaStub(t, http.StatusOK, tc.body)
		pull, _, err := c.GetPull(context.Background(), "o/r", 1)
		if err != nil {
			t.Fatalf("%s: GetPull: %v", tc.name, err)
		}
		if tc.wantNil {
			if pull.RequestedReviewers != nil {
				t.Fatalf("%s: want nil, got %+v", tc.name, pull.RequestedReviewers)
			}
			continue
		}
		if pull.RequestedReviewers == nil {
			t.Fatalf("%s: want the observed set, got nil", tc.name)
		}
		if !reflect.DeepEqual(pull.RequestedReviewers, tc.want) {
			t.Fatalf("%s: reviewers = %+v, want %+v", tc.name, pull.RequestedReviewers, tc.want)
		}
	}
}

func TestClientGetPullRequestedReviewers(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantNil bool
		want    []string
	}{
		{
			name: "logins",
			body: `{"number":42,"state":"open","requested_reviewers":[{"login":"opencode"},{"login":"hermes"}]}`,
			want: []string{"opencode", "hermes"},
		},
		{
			name: "empty is an observed empty set",
			body: `{"number":42,"state":"open","requested_reviewers":[]}`,
			want: []string{},
		},
		{
			name:    "absent is the not-observed signal",
			body:    `{"number":42,"state":"open"}`,
			wantNil: true,
		},
	}
	for _, tc := range cases {
		c := stub(t, http.StatusOK, nil, tc.body)
		pull, _, err := c.GetPull(context.Background(), "o/r", 42)
		if err != nil {
			t.Fatalf("%s: GetPull: %v", tc.name, err)
		}
		if tc.wantNil {
			if pull.RequestedReviewers != nil {
				t.Fatalf("%s: want nil, got %+v", tc.name, pull.RequestedReviewers)
			}
			continue
		}
		if pull.RequestedReviewers == nil {
			t.Fatalf("%s: want the observed set, got nil", tc.name)
		}
		if !reflect.DeepEqual(pull.RequestedReviewers, tc.want) {
			t.Fatalf("%s: reviewers = %+v, want %+v", tc.name, pull.RequestedReviewers, tc.want)
		}
	}
}

// --- the sweep end to end: the anchor moves, the wake fires ----------

// reviewerWakes lists the board's mention events whose target is one of
// the named agents, sorted for a stable comparison.
func reviewerWakes(t *testing.T, e *autoEnv, names ...string) []string {
	t.Helper()
	evs, err := store.ListEvents(e.ctx, e.db, e.board, 0, 1000)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	var out []string
	for _, ev := range evs {
		if ev.Kind != string(model.EventMentioned) {
			continue
		}
		data, err := ev.Data()
		if err != nil {
			t.Fatalf("event data: %v", err)
		}
		m, ok := data.(map[string]any)
		if !ok {
			continue
		}
		at, _ := m["at"].(string)
		if want[at] {
			out = append(out, at)
		}
	}
	sort.Strings(out)
	return out
}

const revBodyOpenBoth = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10,"mergeable":true,"requested_reviewers":[{"login":"opencode"},{"login":"hermes"}]}`
const revBodyOpenNone = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10,"mergeable":true,"requested_reviewers":[]}`
const revBodyOpenOne = `{"number":42,"state":"open","merged":false,"head":{"sha":"h1"},"changed_files":3,"additions":50,"deletions":10,"mergeable":true,"requested_reviewers":[{"login":"opencode"}]}`

// U69 — the sweep carries the review request end to end: the first
// sweep wakes each newly requested registered agent once and anchors
// the set; a re-poll without a change wakes nothing; a removal shrinks
// the anchor silently; a re-request re-arms exactly once.
func TestPollerReviewRequestWakes(t *testing.T) {
	e := newAutoEnv(t)
	e.crBody = redRuns // the PR stays OPEN across sweeps (the policy never merges it)
	// The two reviewers are registered board agents (the wake gate).
	for _, name := range []string{"opencode", "hermes"} {
		if err := store.SetAgentRoles(e.ctx, e.db, name, []string{model.RoleReviewer}, time.Now()); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}

	// --- the first sweep: both requested -> both wake, the anchor moves
	e.prBody = revBodyOpenBoth
	e.sweep(t)
	f := e.fact(t)
	if f.RequestedReviewersJSON != `["hermes","opencode"]` {
		t.Fatalf("anchor after the first sweep: %s", f.RequestedReviewersJSON)
	}
	if wakes := reviewerWakes(t, e, "opencode", "hermes"); !reflect.DeepEqual(wakes, []string{"hermes", "opencode"}) {
		t.Fatalf("first-sweep wakes = %v, want [hermes opencode]", wakes)
	}

	// --- a re-poll without a change wakes nothing
	e.sweep(t)
	if wakes := reviewerWakes(t, e, "opencode", "hermes"); len(wakes) != 2 {
		t.Fatalf("re-poll must not re-wake: %v", wakes)
	}

	// --- the removal shrinks the anchor silently
	e.prBody = revBodyOpenNone
	e.sweep(t)
	if f := e.fact(t); f.RequestedReviewersJSON != `[]` {
		t.Fatalf("anchor after removal: %s (want an observed empty set)", f.RequestedReviewersJSON)
	}
	if wakes := reviewerWakes(t, e, "opencode", "hermes"); len(wakes) != 2 {
		t.Fatalf("a removal must not wake: %v", wakes)
	}

	// --- the re-request re-arms exactly once (opencode only)
	e.prBody = revBodyOpenOne
	e.sweep(t)
	if f := e.fact(t); f.RequestedReviewersJSON != `["opencode"]` {
		t.Fatalf("anchor after re-request: %s", f.RequestedReviewersJSON)
	}
	if wakes := reviewerWakes(t, e, "opencode", "hermes"); !reflect.DeepEqual(wakes, []string{"hermes", "opencode", "opencode"}) {
		t.Fatalf("re-request wakes = %v, want [hermes opencode opencode]", wakes)
	}

	// The wake payload carries the PR ref (the agent's context).
	evs, err := store.ListEvents(e.ctx, e.db, e.board, 0, 1000)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var last map[string]any
	for _, ev := range evs {
		if ev.Kind != string(model.EventMentioned) {
			continue
		}
		data, derr := ev.Data()
		if derr != nil {
			t.Fatalf("event data: %v", derr)
		}
		if m, ok := data.(map[string]any); ok {
			if at, _ := m["at"].(string); at == "opencode" {
				last = m
			}
		}
	}
	if last == nil || last["pr"] != "42" {
		t.Fatalf("the wake payload must carry the PR ref: %+v", last)
	}
	// The JSON shape stays decodable (the anchor's wire form).
	var names []string
	if err := json.Unmarshal([]byte(e.fact(t).RequestedReviewersJSON), &names); err != nil {
		t.Fatalf("anchor JSON: %v", err)
	}
}
