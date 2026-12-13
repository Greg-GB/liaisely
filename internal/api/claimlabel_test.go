// SPDX-License-Identifier: AGPL-3.0-only

// claimlabel_test.go — the Remote client's label-filtered claim (M12,
// LIA-246): the wire pin for the board-level claim's optional ?label=
// query. With the label the query param rides the claim path; without
// it the path is bare (byte-for-byte the unfiltered claim — the
// unlabelled wire format is unchanged). The engine's selection law is
// pinned in the logic tests; here the client is exercised end to end
// against a live server: the labelled claim takes the labelled row and
// the flagless claim takes whatever is best.
package api_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
)

func TestRemoteClaimLabel(t *testing.T) {
	dir := t.TempDir()
	srv, err := api.New(api.Config{
		Database: filepath.Join(dir, "claimlabel.db"),
		Listen:   "127.0.0.1:0",
		Token:    itToken,
		Version:  "it",
		Agent:    itAgent,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	// Capture the board-level claim request paths (the wire pin).
	var (
		mu     sync.Mutex
		claims []string
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost &&
			len(r.URL.Path) > len("/claim") && r.URL.Path[len(r.URL.Path)-len("/claim"):] == "/claim" &&
			r.URL.Path[len(r.URL.Path)-len("/claim")-1] != 's' {
			mu.Lock()
			claims = append(claims, r.URL.Path+"|"+r.URL.RawQuery)
			mu.Unlock()
		}
		srv.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	ctx := context.Background()
	remote := api.NewRemote(ts.URL, itToken, itAgent)

	// Setup: a board, an unlabelled row (created first — best in the
	// unfiltered ordering) and a labelled row.
	board, err := remote.CreateBoard(ctx, model.BoardSpec{
		Key: "cl", Name: "Claim Label", Prefix: "CL", Workflow: model.W1Default,
	}, itAgent)
	if err != nil {
		t.Fatalf("create board: %v", err)
	}
	unlabeled, err := remote.CreateTask(ctx, board.Key, model.TaskSpec{Title: "unlabelled"}, itAgent)
	if err != nil {
		t.Fatalf("create unlabelled: %v", err)
	}
	labeled, err := remote.CreateTask(ctx, board.Key, model.TaskSpec{
		Title: "labelled", Labels: []string{"ops"},
	}, itAgent)
	if err != nil {
		t.Fatalf("create labelled: %v", err)
	}
	for _, tk := range []*model.Task{unlabeled, labeled} {
		v := tk.Version
		if _, err := remote.PatchTask(ctx, board.Key, tk.Key,
			logic.TaskPatch{Status: "ready"}, &v, itAgent); err != nil {
			t.Fatalf("move %s to ready: %v", tk.Key, err)
		}
	}

	// The labelled claim: the labelled row is taken (TTL set) and the
	// query param rides the request.
	res, err := remote.Claim(ctx, board.Key, "cl-agent", "ops", nil)
	if err != nil {
		t.Fatalf("labelled claim: %v", err)
	}
	if res.Held || res.Task == nil || res.Task.Key != labeled.Key || res.Task.ClaimExpiresAt == nil {
		t.Fatalf("labelled claim must take the labelled row: %+v", res)
	}
	// The flagless claim: byte-for-byte the unfiltered one — the bare
	// path, and the best remaining ready row (the unlabelled one).
	res2, err := remote.Claim(ctx, board.Key, "cl-agent2", "", nil)
	if err != nil {
		t.Fatalf("unfiltered claim: %v", err)
	}
	if res2.Held || res2.Task == nil || res2.Task.Key != unlabeled.Key {
		t.Fatalf("unfiltered claim must take the unlabelled row: %+v", res2)
	}

	// The wire: the labelled request carries ?label=, the unlabelled
	// request is the bare path (no query string at all).
	mu.Lock()
	got := claims
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("claim requests seen: %v", got)
	}
	wantPath := "/api/v1/boards/" + board.Key + "/claim"
	if got[0] != wantPath+"|label=ops" {
		t.Fatalf("labelled wire = %q, want %q|label=ops", got[0], wantPath)
	}
	if got[1] != wantPath+"|" {
		t.Fatalf("unlabelled wire = %q, want the bare path %q", got[1], wantPath)
	}
}
