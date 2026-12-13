// SPDX-License-Identifier: AGPL-3.0-only

// attention_view_test.go — the attention projection (M13, LIA-311):
// the per-actor pending-decision window. The law under test:
//
//   - a row appears when ANY of the four reason classes holds
//     (review-gate, mention, ops-block, merge-gate);
//   - a row matching several classes appears ONCE, carrying every reason;
//   - the actor-dependent classes (review-gate, mention) need the actor;
//     the actor-independent ones (ops-block, merge-gate) stand alone;
//   - a mention resolves when the actor comments again in its thread;
//   - sorted priority desc, then created_at (the list verbs' order),
//     offset-paged like the other list verbs;
//   - PURE READ: the activity log is unchanged by the projection.
package logic

import (
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// makeLiveReviewer registers the agent with the reviewer role and a
// fresh board touch (the LIA-702 liveness law), so the review rows in
// these fixtures do not carry the gate-empty standing mark — the tests
// that use it pin the other classes, and the gate-empty law gets its
// own test (TestAttentionGateEmptyMark).
func (e *env) makeLiveReviewer(t *testing.T, name string) {
	t.Helper()
	if err := store.UpsertAgent(e.ctx(), e.core.db, name, "", 0, e.clock.now); err != nil {
		t.Fatalf("upsert agent %s: %v", name, err)
	}
	if err := store.SetAgentRoles(e.ctx(), e.core.db, name, []string{model.RoleReviewer}, e.clock.now); err != nil {
		t.Fatalf("set roles %s: %v", name, err)
	}
	if err := store.TouchAgentBoard(e.ctx(), e.core.db, e.board, name, e.clock.now); err != nil {
		t.Fatalf("touch %s: %v", name, err)
	}
}

// seedClasses builds one row per reason class for the actor "owner",
// plus one dual-class row (review-gate AND mention). Returns the keys.
func seedClasses(t *testing.T, e *env) (rgKey, mentionKey, opsKey, mergeKey, dualKey string) {
	t.Helper()

	// review-gate: a review row whose reviewer is the actor.
	rg := e.add(t, "review gate", func(s *model.TaskSpec) {
		s.Reviewer = "owner"
	})
	e.move(t, rg.Key, "ready", "", "setup")
	// claim the rg row as alice (the submitter), then submit to review.
	if _, err := e.core.ClaimTask(e.ctx(), e.board, rg.Key, "alice"); err != nil {
		t.Fatalf("claim rg: %v", err)
	}
	e.move(t, rg.Key, "review", "", "alice")

	// mention: a ready row @mentioned by alice, no owner comment since.
	mention := e.add(t, "mentioned", nil)
	e.move(t, mention.Key, "ready", "", "setup")
	if _, err := e.core.AddComment(e.ctx(), e.board, mention.Key, "ping", "owner", "alice"); err != nil {
		t.Fatalf("mention comment: %v", err)
	}

	// ops-block: a blocked row with the [ops] label.
	ops := e.add(t, "ops block", func(s *model.TaskSpec) {
		s.Labels = []string{"ops"}
	})
	e.move(t, ops.Key, "ready", "", "setup")
	e.move(t, ops.Key, "blocked", "needs a human", "setup")

	// merge-gate: a held row whose kind-pr artifact's PR is open
	// (the poller's fact path: no agent registration needed).
	merge := e.add(t, "merge gate", nil)
	e.move(t, merge.Key, "ready", "", "setup")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, merge.Key, "alice"); err != nil {
		t.Fatalf("claim merge: %v", err)
	}
	if _, err := e.patchArtifacts(t, merge.Key, []model.Artifact{{Kind: "pr", Ref: "42"}}, "alice"); err != nil {
		t.Fatalf("patch artifact: %v", err)
	}
	if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, merge.Key,
		model.PRFactReport{PR: "42", State: "open"}); err != nil {
		t.Fatalf("report pr fact: %v", err)
	}

	// dual: the rg row gains an unresolved mention -> two reasons,
	// one entry.
	dualKey = rg.Key
	if _, err := e.core.AddComment(e.ctx(), e.board, rg.Key, "please look", "owner", "alice"); err != nil {
		t.Fatalf("dual comment: %v", err)
	}
	return rg.Key, mention.Key, ops.Key, merge.Key, dualKey
}

// reasonsOf collects one entry's reason strings, failing the test when
// the key is missing from the page.
func reasonsOf(t *testing.T, page *model.Page[model.AttentionEntry], key string) []string {
	t.Helper()
	for _, en := range page.Items {
		if en.Key == key {
			out := make([]string, 0, len(en.Reasons))
			for _, r := range en.Reasons {
				out = append(out, r.Reason)
			}
			return out
		}
	}
	t.Fatalf("entry %q missing from the page: %+v", key, page)
	return nil
}

func TestAttentionReasonClasses(t *testing.T) {
	e := newEnv(t, model.W1Default)
	rg, mention, ops, merge, _ := seedClasses(t, e)
	// The review-gate row's reviewer is live (the LIA-702 standing mark
	// stays out of this test: it pins the other classes).
	e.makeLiveReviewer(t, "owner")

	page, err := e.core.Attention(e.ctx(), e.board, "owner", 0, 0)
	if err != nil {
		t.Fatalf("attention: %v", err)
	}
	if len(page.Items) != 4 {
		t.Fatalf("want exactly the 4 seeded rows, got %d: %+v", len(page.Items), page.Items)
	}
	for _, r := range reasonsOf(t, page, rg) {
		if r != model.AttentionReviewGate && r != model.AttentionMention {
			t.Fatalf("rg reasons: %v, want review-gate + mention (the dual row)", reasonsOf(t, page, rg))
		}
	}
	if got := len(reasonsOf(t, page, rg)); got != 2 {
		t.Fatalf("the dual row must carry BOTH reasons, got %d: %v", got, reasonsOf(t, page, rg))
	}
	if r := reasonsOf(t, page, mention); len(r) != 1 || r[0] != model.AttentionMention {
		t.Fatalf("mention row: %v, want [mention]", r)
	}
	// the mention carries the newest unresolved comment's id
	for _, en := range page.Items {
		if en.Key == mention {
			for _, r := range en.Reasons {
				if r.Reason == model.AttentionMention && (r.CommentSeq == nil || *r.CommentSeq <= 0) {
					t.Fatalf("mention reason must carry the comment id: %+v", r)
				}
			}
		}
	}
	if r := reasonsOf(t, page, ops); len(r) != 1 || r[0] != model.AttentionOpsBlock {
		t.Fatalf("ops row: %v, want [ops-block]", r)
	}
	if r := reasonsOf(t, page, merge); len(r) != 1 || r[0] != model.AttentionMergeGate {
		t.Fatalf("merge row: %v, want [merge-gate]", r)
	}
}

// TestAttentionActorIndependent — without an actor only the
// actor-independent classes (ops-block, merge-gate) can hold.
func TestAttentionActorIndependent(t *testing.T) {
	e := newEnv(t, model.W1Default)
	_, _, ops, merge, _ := seedClasses(t, e)
	// The review-gate row's reviewer is live (the LIA-702 standing mark
	// stays out of this test: it pins the actor-independent set).
	e.makeLiveReviewer(t, "owner")

	page, err := e.core.Attention(e.ctx(), e.board, "", 0, 0)
	if err != nil {
		t.Fatalf("attention (no actor): %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("want the 2 actor-independent rows, got %d: %+v", len(page.Items), page.Items)
	}
	if r := reasonsOf(t, page, ops); len(r) != 1 || r[0] != model.AttentionOpsBlock {
		t.Fatalf("ops row: %v", r)
	}
	if r := reasonsOf(t, page, merge); len(r) != 1 || r[0] != model.AttentionMergeGate {
		t.Fatalf("merge row: %v", r)
	}
}

// TestAttentionEmptyPage — an actor that is neither reviewer nor
// mentioned, on a board with no ops-blocked or open-PR rows, gets an
// empty page (not an error).
func TestAttentionEmptyPage(t *testing.T) {
	e := newEnv(t, model.W1Default)
	// A review row reviewed by someone else, a mention of someone else,
	// and a plain ready row: none of the classes holds for "owner".
	// "bob" is a LIVE reviewer (LIA-702): the review row's gate can be
	// closed from the roster, so no gate-empty mark either.
	k1 := e.add(t, "other review", func(s *model.TaskSpec) { s.Reviewer = "bob" })
	e.makeLiveReviewer(t, "bob")
	e.move(t, k1.Key, "ready", "", "setup")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, k1.Key, "alice"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	e.move(t, k1.Key, "review", "", "alice")
	k2 := e.add(t, "other mention", nil)
	if _, err := e.core.AddComment(e.ctx(), e.board, k2.Key, "hi bob", "bob", "alice"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	k3 := e.add(t, "plain", nil)

	page, err := e.core.Attention(e.ctx(), e.board, "owner", 0, 0)
	if err != nil {
		t.Fatalf("attention: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("want an empty page, got: %+v", page.Items)
	}
	if page.NextCursor != nil {
		t.Fatalf("an empty page carries no next_cursor: %v", *page.NextCursor)
	}
	_ = k3
}

// TestAttentionMentionResolves — the actor's own later comment in the
// thread resolves the mention: the row drops out of the window.
func TestAttentionMentionResolves(t *testing.T) {
	e := newEnv(t, model.W1Default)
	k := e.add(t, "resolved mention", nil)
	if _, err := e.core.AddComment(e.ctx(), e.board, k.Key, "ping", "owner", "alice"); err != nil {
		t.Fatalf("mention: %v", err)
	}
	page, err := e.core.Attention(e.ctx(), e.board, "owner", 0, 0)
	if err != nil {
		t.Fatalf("attention: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Key != k.Key {
		t.Fatalf("unresolved mention must surface: %+v", page.Items)
	}
	// owner answers in the same thread: resolved.
	if _, err := e.core.AddComment(e.ctx(), e.board, k.Key, "on it", "", "owner"); err != nil {
		t.Fatalf("answer: %v", err)
	}
	page, err = e.core.Attention(e.ctx(), e.board, "owner", 0, 0)
	if err != nil {
		t.Fatalf("attention: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("the resolved mention must drop out: %+v", page.Items)
	}
}

// TestAttentionPagingAndOrder — three matching rows of equal priority
// (the default): created_at asc order, offset paging with next_cursor.
func TestAttentionPagingAndOrder(t *testing.T) {
	e := newEnv(t, model.W1Default)
	// Three mentioned rows, created in order a, b, c (all priority 2).
	var keys []string
	for _, title := range []string{"p1", "p2", "p3"} {
		k := e.add(t, title, nil).Key
		if _, err := e.core.AddComment(e.ctx(), e.board, k, "ping", "owner", "alice"); err != nil {
			t.Fatalf("mention %s: %v", title, err)
		}
		keys = append(keys, k)
	}

	page, err := e.core.Attention(e.ctx(), e.board, "owner", 2, 0)
	if err != nil {
		t.Fatalf("attention: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("want 2 items on the first page, got %d", len(page.Items))
	}
	if page.Items[0].Key != keys[0] || page.Items[1].Key != keys[1] {
		t.Fatalf("order: %v %v, want %v %v (created_at asc)",
			page.Items[0].Key, page.Items[1].Key, keys[0], keys[1])
	}
	if page.NextCursor == nil || *page.NextCursor != "2" {
		t.Fatalf("next_cursor: %v, want \"2\"", page.NextCursor)
	}
	page, err = e.core.Attention(e.ctx(), e.board, "owner", 2, 2)
	if err != nil {
		t.Fatalf("attention (cursor): %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Key != keys[2] {
		t.Fatalf("second page: %+v, want only %v", page.Items, keys[2])
	}
	if page.NextCursor != nil {
		t.Fatalf("final page carries no next_cursor: %v", *page.NextCursor)
	}
}

// TestAttentionNoStateChange — the projection is a pure read: the
// activity log's position is unchanged by the call.
func TestAttentionNoStateChange(t *testing.T) {
	e := newEnv(t, model.W1Default)
	_, _, _, _, _ = seedClasses(t, e)
	before := e.lastSeq(t)
	if _, err := e.core.Attention(e.ctx(), e.board, "owner", 0, 0); err != nil {
		t.Fatalf("attention: %v", err)
	}
	if _, err := e.core.Attention(e.ctx(), e.board, "", 5, 1); err != nil {
		t.Fatalf("attention (paged): %v", err)
	}
	if after := e.lastSeq(t); after != before {
		t.Fatalf("the read moved the activity log: seq %d -> %d", before, after)
	}
}

// TestAttentionPriorityOrder — a higher-priority matching row comes
// first regardless of creation order.
func TestAttentionPriorityOrder(t *testing.T) {
	e := newEnv(t, model.W1Default)
	lo := e.add(t, "low", nil).Key
	if _, err := e.core.AddComment(e.ctx(), e.board, lo, "ping", "owner", "alice"); err != nil {
		t.Fatalf("mention: %v", err)
	}
	hi := e.add(t, "high", func(s *model.TaskSpec) { s.Priority = 3 }).Key
	if _, err := e.core.AddComment(e.ctx(), e.board, hi, "ping", "owner", "alice"); err != nil {
		t.Fatalf("mention: %v", err)
	}
	page, err := e.core.Attention(e.ctx(), e.board, "owner", 0, 0)
	if err != nil {
		t.Fatalf("attention: %v", err)
	}
	if len(page.Items) != 2 || page.Items[0].Key != hi || page.Items[1].Key != lo {
		t.Fatalf("priority desc order: %+v, want %v then %v", page.Items, hi, lo)
	}
}

// TestAttentionUnknownBoard — a read on a missing board is the
// canonical NOT_FOUND (like every other board-scoped read).
func TestAttentionUnknownBoard(t *testing.T) {
	e := newEnv(t, model.W1Default)
	_, err := e.core.Attention(e.ctx(), "nope", "owner", 0, 0)
	if err == nil {
		t.Fatal("want NOT_FOUND, got nil error")
	}
	ve, ok := model.As(err)
	if !ok || ve.Code != model.CodeNotFound {
		t.Fatalf("want NOT_FOUND, got: %v", err)
	}
}

// TestAttentionTerminalRowLaw — LIA-681: a terminal row (done/cancelled)
// needs no click — it leaves the window. A mention on a done row is
// history, not a pending decision.
func TestAttentionTerminalRowLaw(t *testing.T) {
	e := newEnv(t, model.W1Default)
	done := e.add(t, "done row", nil)
	e.move(t, done.Key, "ready", "", "setup")
	// A mention from alice on the row, before it goes done.
	if _, err := e.core.AddComment(e.ctx(), e.board, done.Key, "please look", "owner", "alice"); err != nil {
		t.Fatalf("mention comment: %v", err)
	}
	e.move(t, done.Key, "done", "evidence", "alice")

	page, err := e.core.Attention(e.ctx(), e.board, "owner", 0, 0)
	if err != nil {
		t.Fatalf("attention: %v", err)
	}
	for _, en := range page.Items {
		if en.Key == done.Key {
			t.Fatalf("a terminal (done) row must leave the attention window: %+v", en)
		}
	}
	if len(page.Items) != 0 {
		t.Fatalf("no other rows are seeded; the window must be empty, got %d: %+v", len(page.Items), page.Items)
	}
}

// TestAttentionMentionSeenByRead — LIA-681: a @mention is seen when the
// mentioned agent's read watermark reaches the mention's comment. A read
// of the thread by the mentioned agent is the acknowledgment — the
// cross-review verdict needs a look, not a reply. The row leaves the
// window after the read; a read by a DIFFERENT agent does not clear it.
func TestAttentionMentionSeenByRead(t *testing.T) {
	e := newEnv(t, model.W1Default)
	// (1) A live row @mentioned by alice to owner -> owner is in the window.
	mention := e.add(t, "mentioned live row", nil)
	e.move(t, mention.Key, "ready", "", "setup")
	if _, err := e.core.AddComment(e.ctx(), e.board, mention.Key, "please look", "owner", "alice"); err != nil {
		t.Fatalf("mention comment: %v", err)
	}
	page, err := e.core.Attention(e.ctx(), e.board, "owner", 0, 0)
	if err != nil {
		t.Fatalf("attention: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Key != mention.Key {
		t.Fatalf("owner must be in the window for the mention, got: %+v", page.Items)
	}

	// (2) A read by a DIFFERENT agent (alice) does not clear owner's mention.
	if _, err := e.core.GetTask(e.ctx(), e.board, mention.Key, "alice"); err != nil {
		t.Fatalf("alice read: %v", err)
	}
	page, _ = e.core.Attention(e.ctx(), e.board, "owner", 0, 0)
	if len(page.Items) != 1 || page.Items[0].Key != mention.Key {
		t.Fatalf("a read by another agent must not clear the mention, got: %+v", page.Items)
	}

	// (3) The mentioned agent's own read clears it.
	if _, err := e.core.GetTask(e.ctx(), e.board, mention.Key, "owner"); err != nil {
		t.Fatalf("owner read: %v", err)
	}
	page, _ = e.core.Attention(e.ctx(), e.board, "owner", 0, 0)
	if len(page.Items) != 0 {
		t.Fatalf("the mentioned agent's read must clear the mention, got: %+v", page.Items)
	}
}

// TestAttentionMentionReadBeforeComment — LIA-681: a read that happened
// BEFORE the mention (watermark below the mention's comment id) does not
// clear it. The mention is newer than the read, so it is still pending.
func TestAttentionMentionReadBeforeComment(t *testing.T) {
	e := newEnv(t, model.W1Default)
	row := e.add(t, "read then mentioned", nil)
	e.move(t, row.Key, "ready", "", "setup")
	// owner reads the (empty) thread first — watermark = 0.
	if _, err := e.core.GetTask(e.ctx(), e.board, row.Key, "owner"); err != nil {
		t.Fatalf("owner read: %v", err)
	}
	// ...then alice mentions owner. The mention's comment id is > 0, above
	// the watermark, so the mention is still pending.
	if _, err := e.core.AddComment(e.ctx(), e.board, row.Key, "please look", "owner", "alice"); err != nil {
		t.Fatalf("mention comment: %v", err)
	}
	page, err := e.core.Attention(e.ctx(), e.board, "owner", 0, 0)
	if err != nil {
		t.Fatalf("attention: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Key != row.Key {
		t.Fatalf("a mention posted after the read must stay pending, got: %+v", page.Items)
	}
}

// TestAttentionCommentSeqAlias — LIA-681: the comment object carries
// comment_seq (an alias of its id) so a client can join the attention
// mention reason's comment_seq to the comment object without guessing.
func TestAttentionCommentSeqAlias(t *testing.T) {
	e := newEnv(t, model.W1Default)
	row := e.add(t, "seq alias", nil)
	e.move(t, row.Key, "ready", "", "setup")
	if _, err := e.core.AddComment(e.ctx(), e.board, row.Key, "hello", "alice", "bob"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	st, err := e.core.GetTask(e.ctx(), e.board, row.Key, "")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(st.Comments) != 1 {
		t.Fatalf("want 1 comment, got %d", len(st.Comments))
	}
	c := st.Comments[0]
	if c.CommentSeq != c.ID {
		t.Fatalf("comment_seq must alias the comment's id: seq=%d id=%d", c.CommentSeq, c.ID)
	}
	if c.CommentSeq == 0 {
		t.Fatalf("comment_seq must be set, got 0")
	}
}

// TestAttentionGateEmptyMark — LIA-702: a row in the review role whose
// gate no live agent can close carries the review-gate-empty reason
// (actor-independent, like ops-block and merge-gate). It clears the
// moment a live reviewer exists — the roster's liveness law (a board
// touch inside the window), not the row's own state. The standing
// condition (no live reviewer at all) is what the 2026-12-03 incident
// hit: the owner's agent row vanished and the gate died silently.
func TestAttentionGateEmptyMark(t *testing.T) {
	e := newEnv(t, model.W1Default)

	// "rev": carries the reviewer role, but its board touch is an hour
	// old — outside the liveness window (dead).
	if err := store.UpsertAgent(e.ctx(), e.core.db, "rev", "", 0, e.clock.now); err != nil {
		t.Fatalf("upsert rev: %v", err)
	}
	if err := store.SetAgentRoles(e.ctx(), e.core.db, "rev", []string{model.RoleReviewer}, e.clock.now); err != nil {
		t.Fatalf("roles rev: %v", err)
	}
	if err := store.TouchAgentBoard(e.ctx(), e.core.db, e.board, "rev", e.clock.now.Add(-time.Hour)); err != nil {
		t.Fatalf("stale touch rev: %v", err)
	}
	// "worker": a live agent with no roles (the submitter).
	if err := store.UpsertAgent(e.ctx(), e.core.db, "worker", "", 0, e.clock.now); err != nil {
		t.Fatalf("upsert worker: %v", err)
	}
	if err := store.TouchAgentBoard(e.ctx(), e.core.db, e.board, "worker", e.clock.now); err != nil {
		t.Fatalf("fresh touch worker: %v", err)
	}

	// Row 1: in review, reviewer "rev" (dead) — the stuck row.
	gated := e.add(t, "gate empty", func(s *model.TaskSpec) { s.Reviewer = "rev" })
	e.move(t, gated.Key, "ready", "", "setup")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, gated.Key, "worker"); err != nil {
		t.Fatalf("claim gated: %v", err)
	}
	e.move(t, gated.Key, "review", "", "worker")

	// Row 2: NOT in review (ready), same dead reviewer — no mark: the
	// gate is not stuck until the row reaches the review role.
	active := e.add(t, "not in review", func(s *model.TaskSpec) { s.Reviewer = "rev" })
	e.move(t, active.Key, "ready", "", "setup")

	// Row 3: the owner-vanishing shape — a live reviewer at entry, then
	// the agent row deleted (the review keeps the dangling name).
	ghost := e.add(t, "orphaned gate", func(s *model.TaskSpec) { s.Reviewer = "ghost" })
	if err := store.UpsertAgent(e.ctx(), e.core.db, "ghost", "", 0, e.clock.now); err != nil {
		t.Fatalf("upsert ghost: %v", err)
	}
	if err := store.SetAgentRoles(e.ctx(), e.core.db, "ghost", []string{model.RoleReviewer}, e.clock.now); err != nil {
		t.Fatalf("roles ghost: %v", err)
	}
	if err := store.TouchAgentBoard(e.ctx(), e.core.db, e.board, "ghost", e.clock.now); err != nil {
		t.Fatalf("touch ghost: %v", err)
	}
	e.move(t, ghost.Key, "ready", "", "setup")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, ghost.Key, "worker"); err != nil {
		t.Fatalf("claim ghost: %v", err)
	}
	e.move(t, ghost.Key, "review", "", "worker")
	if _, err := store.DeleteAgent(e.ctx(), e.core.db, "ghost"); err != nil {
		t.Fatalf("delete ghost: %v", err)
	}

	// Phase 1: no live reviewer — both review rows carry the mark
	// (actor-independent: the actorless read sees it too), the ready row
	// does not.
	for _, actor := range []string{"", "owner"} {
		page, err := e.core.Attention(e.ctx(), e.board, actor, 0, 0)
		if err != nil {
			t.Fatalf("attention (%q): %v", actor, err)
		}
		if r := reasonsOf(t, page, gated.Key); len(r) != 1 || r[0] != model.AttentionGateEmpty {
			t.Fatalf("gated row (actor %q): %v, want [review-gate-empty]", actor, r)
		}
		if r := reasonsOf(t, page, ghost.Key); len(r) != 1 || r[0] != model.AttentionGateEmpty {
			t.Fatalf("orphaned row (actor %q): %v, want [review-gate-empty]", actor, r)
		}
		// The ready row is not in the window at all (the mark needs the
		// review role) — scan for absence; reasonsOf wants a present row.
		for _, en := range page.Items {
			if en.Key == active.Key {
				t.Fatalf("ready row (actor %q) must not be in the window (not in the review role): %+v", actor, en)
			}
		}
	}

	// Phase 2: "rev" touches the board again — a live reviewer exists.
	// The mark clears on every row, whatever name the row carries.
	e.clock.now = e.clock.now.Add(time.Hour)
	if err := store.TouchAgentBoard(e.ctx(), e.core.db, e.board, "rev", e.clock.now); err != nil {
		t.Fatalf("fresh touch rev: %v", err)
	}
	page, err := e.core.Attention(e.ctx(), e.board, "", 0, 0)
	if err != nil {
		t.Fatalf("attention (live reviewer): %v", err)
	}
	for _, en := range page.Items {
		for _, r := range en.Reasons {
			if r.Reason == model.AttentionGateEmpty {
				t.Fatalf("row %s still carries review-gate-empty with a live reviewer: %+v", en.Key, en.Reasons)
			}
		}
	}
}
