// SPDX-License-Identifier: AGPL-3.0-only

// comments_test.go — the PR comment surfacing's sweep (LIA-469,
// docs/github-integration.md): the acceptance gate over a stubbed
// comment endpoint (the new comments land in the task thread within
// one slow sweep, poller-authored, written exactly once; a re-sweep
// with no new comments writes nothing), the first-observation seed
// (the PR's existing history is not replayed), and the gate-off
// silence (the flag off = zero comment-endpoint calls).
// The poller runs with its token set, so slowTick's other passes run
// too — the stub answers their endpoints as well.
package ghpoll

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// commentStub is the stub's state: the two comment endpoints' current
// answers, and the hit counter per endpoint (the gate-off silence's
// witness).
type commentStub struct {
	issueJSON  string
	reviewJSON string
	issueHits  atomic.Int64
	reviewHits atomic.Int64
}

func (s *commentStub) handle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-RateLimit-Remaining", "5000")
	switch {
	case r.URL.Path == "/repos/o/r/issues/42/comments":
		s.issueHits.Add(1)
		io.WriteString(w, s.issueJSON)
	case r.URL.Path == "/repos/o/r/pulls/42/comments":
		s.reviewHits.Add(1)
		io.WriteString(w, s.reviewJSON)
	case r.URL.Path == "/repos/o/r/pulls":
		io.WriteString(w, `[]`) // the link list: no citations
	case r.URL.Path == "/repos/o/r/pulls/42":
		io.WriteString(w, openBody) // the artifact sweep's state GET
	case strings.HasPrefix(r.URL.Path, "/repos/o/r/commits/"):
		io.WriteString(w, `[]`) // the policy's check runs: none
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// newCommentsPenv is one surfacing under test: the base penv (board,
// the PR-carrying row) with the client pointed at the comment stub.
func newCommentsPenv(t *testing.T, commentsEnabled bool, issueJSON, reviewJSON string) *penv {
	t.Helper()
	e := newPenvBase(t)
	e.patchArtifact(t, "42")
	stub := &commentStub{issueJSON: issueJSON, reviewJSON: reviewJSON}
	srv := httptest.NewServer(http.HandlerFunc(stub.handle))
	t.Cleanup(srv.Close)
	cfg := Config{
		Token: "tok", Repo: "o/r", BaseURL: srv.URL,
		Interval: time.Minute, Fast: time.Second, Comments: commentsEnabled,
	}
	e.p = New(cfg, e.db, e.core, discardLog())
	e.stub = stub
	return e
}

// TestCommentSurfacingAcceptance — the acceptance gate: the PR carries
// existing history (seeded silently on the first sweep); a new issue
// comment and a new review comment then land in the task thread within
// ONE slow sweep — poller-authored, one comment each, and the re-sweep
// writes NOTHING (no second comment, no second event).
func TestCommentSurfacingAcceptance(t *testing.T) {
	historyIssue := `[{"id":100,"user":{"login":"rev"},"body":"the existing history","html_url":"https://github.com/o/r/pull/42#issuecomment-100","created_at":"2026-11-23T09:00:00Z"}]`
	historyReview := `[{"id":900,"user":{"login":"rev"},"body":"the existing review","html_url":"https://github.com/o/r/pull/42#pullrequestreview-900","created_at":"2026-11-23T09:00:00Z"}]`
	e := newCommentsPenv(t, true, historyIssue, historyReview)

	// The first sweep seeds the cursor: the existing history is not
	// replayed (the engine law), so the thread stays empty.
	e.p.slowTick(e.ctx)
	if got := e.commentCount(t); got != 0 {
		t.Fatalf("first sweep surfaced %d comments, want 0 (the seed)", got)
	}

	// A human posts two new comments (issue + review).
	newIssue := `[
		{"id":100,"user":{"login":"rev"},"body":"the existing history","html_url":"https://github.com/o/r/pull/42#issuecomment-100","created_at":"2026-11-23T09:00:00Z"},
		{"id":101,"user":{"login":"alice"},"body":"the new issue comment","html_url":"https://github.com/o/r/pull/42#issuecomment-101","created_at":"2026-11-23T10:00:00Z"}
	]`
	newReview := `[
		{"id":900,"user":{"login":"rev"},"body":"the existing review","html_url":"https://github.com/o/r/pull/42#pullrequestreview-900","created_at":"2026-11-23T09:00:00Z"},
		{"id":901,"user":{"login":"bob"},"body":"the new review comment","html_url":"https://github.com/o/r/pull/42#pullrequestreview-901","created_at":"2026-11-23T10:30:00Z"}
	]`
	e.stub.issueJSON = newIssue
	e.stub.reviewJSON = newReview

	// One slow sweep: both new comments land, poller-authored.
	e.p.slowTick(e.ctx)
	got := e.comments(t)
	if len(got) != 2 {
		t.Fatalf("after the new comments' sweep: %d comments, want 2", len(got))
	}
	// The thread lists newest first: match by content, not position.
	byReviewer := map[string]model.Comment{}
	for _, c := range got {
		if c.Author != model.PollerActor {
			t.Fatalf("comment author = %q, want %q", c.Author, model.PollerActor)
		}
		if !strings.Contains(c.Body, "Source: https://github.com/o/r/pull/42#") {
			t.Fatalf("comment missing the Source: line: %q", c.Body)
		}
		for _, want := range []string{"alice", "bob"} {
			if strings.Contains(c.Body, "@"+want) {
				byReviewer[want] = c
			}
		}
	}
	if _, ok := byReviewer["alice"]; !ok {
		t.Fatalf("the new issue comment (by alice) did not land: %v", got)
	}
	if _, ok := byReviewer["bob"]; !ok {
		t.Fatalf("the new review comment (by bob) did not land: %v", got)
	}

	// The re-sweep with no new comments writes NOTHING: no second
	// comment, no second event.
	before := e.commentedEvents(t)
	e.p.slowTick(e.ctx)
	if got := e.commentCount(t); got != 2 {
		t.Fatalf("re-sweep wrote %d comments total, want 2", got)
	}
	if got := e.commentedEvents(t); got != before {
		t.Fatalf("re-sweep wrote %d task-commented events, want %d", got, before)
	}
}

// TestCommentSurfacingGateOff — the flag off: the pass is skipped,
// zero comment-endpoint calls (byte-for-byte today's sweep).
func TestCommentSurfacingGateOff(t *testing.T) {
	history := `[{"id":100,"user":{"login":"rev"},"body":"x","html_url":"https://x","created_at":"2026-11-23T09:00:00Z"}]`
	e := newCommentsPenv(t, false, history, history)
	e.p.slowTick(e.ctx)
	if got := e.stub.issueHits.Load(); got != 0 {
		t.Fatalf("gate off: %d issue-endpoint calls, want 0", got)
	}
	if got := e.stub.reviewHits.Load(); got != 0 {
		t.Fatalf("gate off: %d review-endpoint calls, want 0", got)
	}
	if got := e.commentCount(t); got != 0 {
		t.Fatalf("gate off: %d comments, want 0", got)
	}
}

// commentCount is the row's task-comment total (the surfacing's
// witness).
func (e *penv) commentCount(t *testing.T) int {
	t.Helper()
	return len(e.comments(t))
}

// comments is the row's task comments (oldest first).
func (e *penv) comments(t *testing.T) []model.Comment {
	t.Helper()
	page, err := e.core.ListComments(e.ctx, e.board, e.task, 100, 0)
	if err != nil {
		t.Fatalf("list comments: %v", err)
	}
	return page.Items
}

// commentedEvents is the board's task-commented event count (the
// re-sweep's zero-write witness).
func (e *penv) commentedEvents(t *testing.T) int {
	t.Helper()
	evs, err := store.ListEvents(e.ctx, e.db, e.board, 0, 500)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == string(model.EventCommented) {
			n++
		}
	}
	return n
}
