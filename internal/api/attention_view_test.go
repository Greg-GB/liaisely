// SPDX-License-Identifier: AGPL-3.0-only

// attention_view_test.go — M13, LIA-311: the attention projection on
// the REST face. Seeds one row per reason class (all through the wire —
// no engine shortcuts), then asserts the per-actor window: the
// actor-dependent classes need the actor, the actor-independent ones
// (ops-block, merge-gate) stand alone, and an actor with no pending
// decisions gets an empty page (200).
package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// attTask is the create/claim response shape the seed needs.
type attTask struct {
	Key     string `json:"key"`
	Version int    `json:"version"`
}

// attSetup seeds the board "att" with one row per reason class for the
// actor "alice": the review row (reviewer alice), the mention row
// (@alice), the ops row (blocked + [ops]), and the pr row (kind-pr
// artifact with an open PR fact). Returns the keys, in that order.
func attSetup(t *testing.T, e *itEnv) [4]string {
	t.Helper()
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "Attention", "key": "att"}))
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}

	create := func(body map[string]any) string {
		t.Helper()
		st, data := e.do(t, "POST", "/api/v1/boards/att/tasks", itHeaders(itAgent), jsonBody(t, body))
		if st != http.StatusCreated {
			t.Fatalf("create task %v: %d %s", body, st, data)
		}
		var tk attTask
		if err := json.Unmarshal(data, &tk); err != nil {
			t.Fatalf("task key: %v\n%s", err, data)
		}
		return tk.Key
	}
	patchAs := func(agent, key, body string) {
		t.Helper()
		st, data := e.do(t, "PATCH", "/api/v1/boards/att/tasks/"+key, itHeaders(agent),
			[]byte(body))
		if st != http.StatusOK {
			t.Fatalf("patch %s: %d %s", key, st, data)
		}
	}
	patch := func(key, body string) { patchAs(itAgent, key, body) }

	// 1. review-gate: a review row whose reviewer is the actor (the
	//    submitter claims it first: review is only reachable from the
	//    active role).
	k1 := create(map[string]any{"title": "review row", "reviewer": "alice"})
	patch(k1, `{"status":"ready","version":1}`)
	st, data = e.do(t, "POST", "/api/v1/boards/att/tasks/"+k1+"/claim", itHeaders("bob"), nil)
	if st != http.StatusOK {
		t.Fatalf("claim %s: %d %s", k1, st, data)
	}
	var claimed1 struct {
		Task attTask `json:"task"`
	}
	if err := json.Unmarshal(data, &claimed1); err != nil {
		t.Fatalf("claim response: %v\n%s", err, data)
	}
	patchAs("bob", k1, fmt.Sprintf(`{"status":"review","version":%d}`, claimed1.Task.Version))

	// 2. mention: a ready row @mentioned by someone else.
	k2 := create(map[string]any{"title": "mention row"})
	patch(k2, `{"status":"ready","version":1}`)
	st, data = e.do(t, "POST", "/api/v1/boards/att/tasks/"+k2+"/comments", itHeaders(itAgent),
		jsonBody(t, map[string]any{"body": "ping", "at": "alice"}))
	if st != http.StatusCreated {
		t.Fatalf("mention comment: %d %s", st, data)
	}

	// 3. ops-block: a blocked row with the [ops] label.
	k3 := create(map[string]any{"title": "ops row", "labels": []string{"ops"}})
	patch(k3, `{"status":"ready","version":1}`)
	patch(k3, `{"status":"blocked","note":"needs a human","version":2}`)

	// 4. merge-gate: a held row whose kind-pr artifact's PR is open
	//    (reported through the wire by the claiming agent).
	k4 := create(map[string]any{"title": "pr row"})
	patch(k4, `{"status":"ready","version":1}`)
	st, data = e.do(t, "POST", "/api/v1/boards/att/tasks/"+k4+"/claim", itHeaders("bob"), nil)
	if st != http.StatusOK {
		t.Fatalf("claim: %d %s", st, data)
	}
	var claimed struct {
		Task attTask `json:"task"`
	}
	if err := json.Unmarshal(data, &claimed); err != nil {
		t.Fatalf("claim response: %v\n%s", err, data)
	}
	patchAs("bob", k4, fmt.Sprintf(`{"artifacts":[{"kind":"pr","ref":"42"}],"version":%d}`, claimed.Task.Version))
	st, data = e.do(t, "POST", "/api/v1/boards/att/tasks/"+k4+"/pr-facts", itHeaders("bob"),
		jsonBody(t, map[string]any{"pr": "42", "state": "open"}))
	if st != http.StatusOK {
		t.Fatalf("pr fact: %d %s", st, data)
	}
	// The review row's reviewer ("alice") is a LIVE reviewer (LIA-702):
	// this test pins the other classes over the wire — a dead reviewer
	// would add the review-gate-empty mark to the review row (that mark
	// has its own test: TestAttentionGateEmptyMark). Raw store, the
	// established idiom for test fixtures the wire does not expose.
	{
		db, err := store.Open(e.dbPath)
		if err != nil {
			t.Fatalf("open raw store: %v", err)
		}
		defer db.Close()
		if err := store.UpsertAgent(context.Background(), db, "alice", "", 0, time.Now()); err != nil {
			t.Fatalf("upsert alice: %v", err)
		}
		if err := store.SetAgentRoles(context.Background(), db, "alice", []string{model.RoleReviewer}, time.Now()); err != nil {
			t.Fatalf("set alice's reviewer role: %v", err)
		}
		if err := store.TouchAgentBoard(context.Background(), db, "att", "alice", time.Now()); err != nil {
			t.Fatalf("touch alice on att: %v", err)
		}
	}
	return [4]string{k1, k2, k3, k4}
}

// wantAttention asserts the page: the exact key set, and each key's
// exact reason list.
func wantAttention(t *testing.T, st int, data []byte, want map[string][]string) {
	t.Helper()
	if st != http.StatusOK {
		t.Fatalf("attention: %d %s", st, data)
	}
	var page model.Page[model.AttentionEntry]
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("attention page: %v\n%s", err, data)
	}
	if len(page.Items) != len(want) {
		t.Fatalf("want %d entries, got %d: %s", len(want), len(page.Items), data)
	}
	for _, en := range page.Items {
		wantReasons, ok := want[en.Key]
		if !ok {
			t.Fatalf("unexpected entry %q in the page: %s", en.Key, data)
		}
		if len(en.Reasons) != len(wantReasons) {
			t.Fatalf("entry %s: %d reasons, want %d: %s", en.Key, len(en.Reasons), len(wantReasons), data)
		}
		for _, wr := range wantReasons {
			found := false
			for _, r := range en.Reasons {
				if r.Reason == wr {
					found = true
				}
			}
			if !found {
				t.Fatalf("entry %s: reason %q missing: %s", en.Key, wr, data)
			}
		}
	}
}

// TestAttentionREST — the four reason classes over the wire, per actor
// and without one (the actor-independent reasons stand alone).
func TestAttentionREST(t *testing.T) {
	e := newItEnv(t)
	keys := attSetup(t, e)

	// Actor "alice": all four classes hold (review-gate on the review
	// row, mention on the mention row; ops-block and merge-gate are
	// actor-independent).
	st, data := e.do(t, "GET", "/api/v1/boards/att/attention?actor=alice", itHeaders(itAgent), nil)
	wantAttention(t, st, data, map[string][]string{
		keys[0]: {model.AttentionReviewGate},
		keys[1]: {model.AttentionMention},
		keys[2]: {model.AttentionOpsBlock},
		keys[3]: {model.AttentionMergeGate},
	})

	// No actor: only the actor-independent reasons can hold.
	st, data = e.do(t, "GET", "/api/v1/boards/att/attention", itHeaders(itAgent), nil)
	wantAttention(t, st, data, map[string][]string{
		keys[2]: {model.AttentionOpsBlock},
		keys[3]: {model.AttentionMergeGate},
	})

	// An actor with no pending decisions: an empty page, still 200.
	// (The window board carries actor-independent rows, so the empty
	// case needs a board with none of the four classes.)
	st, data = e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "Empty", "key": "att2"}))
	if st != http.StatusCreated {
		t.Fatalf("create empty board: %d %s", st, data)
	}
	st, data = e.do(t, "GET", "/api/v1/boards/att2/attention?actor=nobody", itHeaders(itAgent), nil)
	wantAttention(t, st, data, map[string][]string{})
}

// TestAttentionRESTUnknownBoard — a read on a missing board is the
// canonical 404 (like every other board-scoped read).
func TestAttentionRESTUnknownBoard(t *testing.T) {
	e := newItEnv(t)
	st, data := e.do(t, "GET", "/api/v1/boards/nope/attention", itHeaders(itAgent), nil)
	if st != http.StatusNotFound {
		t.Fatalf("want 404, got %d: %s", st, data)
	}
}
