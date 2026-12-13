// SPDX-License-Identifier: AGPL-3.0-only

// prcomments_test.go — the PR comment surfacing's engine law (LIA-469,
// docs/github-integration.md): the identity law (the PR ref must match
// a kind="pr" artifact), the cursor law (first observation seeds and
// surfaces nothing; a new comment beyond the cursor writes one
// poller-authored comment + one event; a re-observation writes
// nothing), and the no-mention rule (the quoted text is inert — no
// task-mentioned event, no at on the comment).
package logic

import (
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// prCommentTask is one row carrying its PR identity (the assignee's
// patch act, the artifact law).
func prCommentTask(t *testing.T, e *env) string {
	t.Helper()
	tau := e.add(t, "pr comment target", nil)
	if _, err := e.core.MoveTask(e.ctx(), e.board, tau.Key, "ready", "", nil, "setup"); err != nil {
		t.Fatalf("move to ready: %v", err)
	}
	if _, err := e.core.ClaimTask(e.ctx(), e.board, tau.Key, "a1"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	// The move and the claim bumped the version: re-read before the
	// optimistic-concurrency patch.
	fresh, err := e.core.GetTask(e.ctx(), e.board, tau.Key, "")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	arts := []model.Artifact{{Kind: "pr", Ref: "42"}}
	if _, err := e.core.PatchTask(e.ctx(), e.board, tau.Key,
		TaskPatch{Artifacts: &arts}, &fresh.Task.Version, "a1"); err != nil {
		t.Fatalf("patch artifact: %v", err)
	}
	return tau.Key
}

func prCommentComments(t *testing.T, e *env, key string) []model.Comment {
	t.Helper()
	page, err := e.core.ListComments(e.ctx(), e.board, key, 100, 0)
	if err != nil {
		t.Fatalf("list comments: %v", err)
	}
	return page.Items
}

func prCommentEvents(t *testing.T, e *env, kind model.EventKind) []store.Event {
	t.Helper()
	evs, err := store.ListEvents(e.ctx(), e.core.DB(), e.board, 0, 500)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var out []store.Event
	for _, ev := range evs {
		if ev.Kind == string(kind) {
			out = append(out, *ev)
		}
	}
	return out
}

func obs(endpoint string, id int64, author, body, url string) model.PRCommentObs {
	return model.PRCommentObs{
		Endpoint: endpoint, ID: id, Author: author, Body: body, URL: url,
		At: time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC),
	}
}

// TestPRCommentsIdentityLaw — a report for a ref the row does not carry
// is refused before any write (no comment, no event, no cursor row).
func TestPRCommentsIdentityLaw(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := prCommentTask(t, e)

	_, err := e.core.ReportPollerPRComments(e.ctx(), e.board, key, "99",
		[]model.PRCommentObs{obs("issue", 100, "rev", "text", "https://x")})
	if err == nil {
		t.Fatalf("ref 99 (not on the row): no refusal")
	}
	if got := prCommentComments(t, e, key); len(got) != 0 {
		t.Fatalf("refusal wrote %d comments, want 0", len(got))
	}
	if cur, _ := store.GetPRCommentCursor(e.ctx(), e.core.DB(), e.board, key, "99"); cur != nil {
		t.Fatalf("refusal seeded a cursor row")
	}

	// The ref shape law: a non-integer ref is refused too.
	if _, err := e.core.ReportPollerPRComments(e.ctx(), e.board, key, "abc",
		[]model.PRCommentObs{obs("issue", 100, "rev", "text", "https://x")}); err == nil {
		t.Fatalf("ref abc: no refusal")
	}

	// The endpoint law: an unknown endpoint is refused (no write).
	if _, err := e.core.ReportPollerPRComments(e.ctx(), e.board, key, "42",
		[]model.PRCommentObs{obs("bogus", 100, "rev", "text", "https://x")}); err == nil {
		t.Fatalf("endpoint bogus: no refusal")
	}
}

// TestPRCommentsSeed — the first observation seeds the cursor at the
// current max ID per endpoint and surfaces NOTHING: the PR's existing
// history is not the board's to replay.
func TestPRCommentsSeed(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := prCommentTask(t, e)

	n, err := e.core.ReportPollerPRComments(e.ctx(), e.board, key, "42", []model.PRCommentObs{
		obs("issue", 100, "rev", "existing history", "https://x/100"),
		obs("issue", 101, "rev", "existing history", "https://x/101"),
		obs("review", 900, "rev", "existing review", "https://x/900"),
	})
	if err != nil {
		t.Fatalf("seed report: %v", err)
	}
	if n != 0 {
		t.Fatalf("seed surfaced %d comments, want 0", n)
	}
	if got := prCommentComments(t, e, key); len(got) != 0 {
		t.Fatalf("seed wrote %d comments, want 0", len(got))
	}
	if got := prCommentEvents(t, e, model.EventCommented); len(got) != 0 {
		t.Fatalf("seed wrote %d events, want 0", len(got))
	}
	cur, err := store.GetPRCommentCursor(e.ctx(), e.core.DB(), e.board, key, "42")
	if err != nil {
		t.Fatalf("get cursor: %v", err)
	}
	if cur == nil {
		t.Fatalf("seed left no cursor row")
	}
	if cur.IssueCursor != 101 || cur.ReviewCursor != 900 {
		t.Fatalf("seed cursor = (issue %d, review %d), want (101, 900)", cur.IssueCursor, cur.ReviewCursor)
	}
}

// TestPRCommentsSurfacesNew — beyond the cursor, each new comment
// writes ONE poller-authored comment + ONE event (in GitHub's order),
// and the cursor advances to the max observed ID per endpoint.
func TestPRCommentsSurfacesNew(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := prCommentTask(t, e)
	if _, err := e.core.ReportPollerPRComments(e.ctx(), e.board, key, "42",
		[]model.PRCommentObs{
			obs("issue", 100, "rev", "history", "https://x/100"),
			obs("review", 900, "rev", "history", "https://x/900"),
		}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	n, err := e.core.ReportPollerPRComments(e.ctx(), e.board, key, "42", []model.PRCommentObs{
		obs("issue", 100, "rev", "history", "https://x/100"), // below the cursor: skipped
		obs("issue", 101, "rev", "the new issue comment", "https://x/101"),
		obs("review", 901, "rev", "the new review comment", "https://x/901"),
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if n != 2 {
		t.Fatalf("surfaced %d, want 2", n)
	}
	got := prCommentComments(t, e, key)
	if len(got) != 2 {
		t.Fatalf("comments = %d, want 2", len(got))
	}
	// The thread lists newest first: match by content, not position.
	var issueCmt, reviewCmt model.Comment
	for _, c := range got {
		if c.Author != model.PollerActor {
			t.Fatalf("comment author = %q — want board-poller", c.Author)
		}
		switch {
		case strings.Contains(c.Body, "(issue comment on PR #42)"):
			issueCmt = c
		case strings.Contains(c.Body, "(review comment on PR #42)"):
			reviewCmt = c
		default:
			t.Fatalf("unrecognized surfacing comment: %q", c.Body)
		}
	}
	if issueCmt.Body == "" || reviewCmt.Body == "" {
		t.Fatalf("want one issue and one review comment, got: %q, %q", issueCmt.Body, reviewCmt.Body)
	}
	if !strings.Contains(issueCmt.Body, "GitHub PR comment by @rev (issue comment on PR #42)") {
		t.Fatalf("issue comment shape: %q", issueCmt.Body)
	}
	if !strings.Contains(issueCmt.Body, "> the new issue comment") ||
		!strings.Contains(issueCmt.Body, "Source: https://x/101") {
		t.Fatalf("issue comment body: %q", issueCmt.Body)
	}
	if !strings.Contains(reviewCmt.Body, "> the new review comment") ||
		!strings.Contains(reviewCmt.Body, "Source: https://x/901") {
		t.Fatalf("review comment body: %q", reviewCmt.Body)
	}
	evs := prCommentEvents(t, e, model.EventCommented)
	if len(evs) != 2 {
		t.Fatalf("events = %d, want 2", len(evs))
	}
	if evs[0].Actor != model.PollerActor || evs[1].Actor != model.PollerActor {
		t.Fatalf("event actors = %q, %q — want board-poller", evs[0].Actor, evs[1].Actor)
	}
	cur, err := store.GetPRCommentCursor(e.ctx(), e.core.DB(), e.board, key, "42")
	if err != nil || cur == nil {
		t.Fatalf("get cursor: %v %v", err, cur)
	}
	if cur.IssueCursor != 101 || cur.ReviewCursor != 901 {
		t.Fatalf("cursor = (issue %d, review %d), want (101, 901)", cur.IssueCursor, cur.ReviewCursor)
	}
}

// TestPRCommentsResweepNoop — the same observation list again writes
// NOTHING: no comment, no event, no cursor row update.
func TestPRCommentsResweepNoop(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := prCommentTask(t, e)
	list := []model.PRCommentObs{
		obs("issue", 100, "rev", "a", "https://x/100"),
		obs("review", 900, "rev", "b", "https://x/900"),
	}
	if _, err := e.core.ReportPollerPRComments(e.ctx(), e.board, key, "42", list); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if n, err := e.core.ReportPollerPRComments(e.ctx(), e.board, key, "42", list); err != nil {
		t.Fatalf("resweep: %v", err)
	} else if n != 0 {
		t.Fatalf("resweep surfaced %d, want 0", n)
	}
	if got := prCommentComments(t, e, key); len(got) != 0 {
		t.Fatalf("resweep wrote %d comments, want 0", len(got))
	}
	if got := prCommentEvents(t, e, model.EventCommented); len(got) != 0 {
		t.Fatalf("resweep wrote %d events, want 0", len(got))
	}
}

// TestPRCommentsNoMention — an @name inside the quoted GitHub text is
// inert: the surfacing comment carries no at, and no task-mentioned
// event leaves the log (the mention law stays a board act).
func TestPRCommentsNoMention(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := prCommentTask(t, e)
	list := []model.PRCommentObs{obs("issue", 100, "rev", "@a1 please fix", "https://x/100")}
	if _, err := e.core.ReportPollerPRComments(e.ctx(), e.board, key, "42", list); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := e.core.ReportPollerPRComments(e.ctx(), e.board, key, "42",
		[]model.PRCommentObs{obs("issue", 101, "rev", "@a1 still broken", "https://x/101")}); err != nil {
		t.Fatalf("report: %v", err)
	}
	got := prCommentComments(t, e, key)
	if len(got) != 1 {
		t.Fatalf("comments = %d, want 1", len(got))
	}
	if got[0].At != nil && *got[0].At != "" {
		t.Fatalf("surfaced comment carries at=%q — want none", *got[0].At)
	}
	if evs := prCommentEvents(t, e, model.EventMentioned); len(evs) != 0 {
		t.Fatalf("surfacing fired %d mention events, want 0", len(evs))
	}
}

// TestPRCommentsHeadCap — a rendered comment over the board's free-text
// cap is head-capped with the marker; the cursor advances past it
// (one oversized comment does not stall the endpoint).
func TestPRCommentsHeadCap(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := prCommentTask(t, e)
	if _, err := e.core.ReportPollerPRComments(e.ctx(), e.board, key, "42",
		[]model.PRCommentObs{obs("issue", 100, "rev", "seed", "https://x/100")}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	big := strings.Repeat("x", 70000) // over the 64KB default cap
	if _, err := e.core.ReportPollerPRComments(e.ctx(), e.board, key, "42",
		[]model.PRCommentObs{obs("issue", 101, "rev", big, "https://x/101")}); err != nil {
		t.Fatalf("report: %v", err)
	}
	got := prCommentComments(t, e, key)
	if len(got) != 1 {
		t.Fatalf("comments = %d, want 1", len(got))
	}
	if int64(len(got[0].Body)) > MaxInputLen {
		t.Fatalf("over-cap comment = %d bytes, want <= %d", len(got[0].Body), MaxInputLen)
	}
	if !strings.HasSuffix(got[0].Body, prCommentCapMarker) {
		t.Fatalf("over-cap comment not head-capped with the marker")
	}
}
