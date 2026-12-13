// SPDX-License-Identifier: AGPL-3.0-only

// readback_test.go — the write-verb read-back guard (M14, LIA-615): the
// remote client re-reads the row after a 200 on the evidence-bearing
// write verbs (done, move) and refuses — GHOST_WRITE — when the durable
// store does not back the success envelope. The pinned shapes: a stub
// that accepts the write but never persists (the ghost) is refused, and a
// persisting server succeeds with the re-read row.
package api_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// ghostStub is a server whose WRITE verbs answer a 200 success envelope
// but whose task read always returns the unchanged durable row — the
// 2026-11-27 ghost class (a 200 the live engine never executed).
type ghostStub struct {
	row      string // the durable store's truth (what the GET serves)
	envelope string // the write's 200 (what the ghost claims)
}

func (g *ghostStub) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost, http.MethodPatch:
			io.WriteString(w, g.envelope)
		default:
			io.WriteString(w, g.row)
		}
	})
}

// wantGhost asserts the error is the canonical GHOST_WRITE refusal.
func wantGhost(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("the guard must refuse a write the durable store does not back")
	}
	e, ok := model.As(err)
	if !ok || e.Code != model.CodeGhostWrite {
		t.Fatalf("error = %v, want GHOST_WRITE", err)
	}
}

// TestReadBackGhostStatus — a write verb whose 200 envelope claims a
// status the durable row does not carry is refused. The done and move
// verbs both ride the guard.
func TestReadBackGhostStatus(t *testing.T) {
	ctx := context.Background()
	// The durable row: in_progress, version 5. The ghost's done
	// envelope: done, version 6.
	stub := &ghostStub{
		row:      `{"id":1,"key":"T-1","board":"t","status":"in_progress","version":5}`,
		envelope: `{"id":1,"key":"T-1","board":"t","status":"done","version":6}`,
	}
	ts := httptest.NewServer(stub.handler())
	defer ts.Close()
	remote := api.NewRemote(ts.URL, "tok", "a")

	if _, err := remote.Done(ctx, "t", "T-1", "done note", nil, "a"); err == nil {
		t.Fatal("done: the guard must refuse a done the store does not back")
	} else {
		wantGhost(t, err)
	}
}

// TestReadBackGhostVersion — the status matches but the durable row's
// version is behind the envelope's: a ghost answering from a stale store.
func TestReadBackGhostVersion(t *testing.T) {
	ctx := context.Background()
	stub := &ghostStub{
		// The store says done (the status matches) but at version 5.
		row:      `{"id":1,"key":"T-1","board":"t","status":"done","version":5}`,
		envelope: `{"id":1,"key":"T-1","board":"t","status":"done","version":7}`,
	}
	ts := httptest.NewServer(stub.handler())
	defer ts.Close()
	remote := api.NewRemote(ts.URL, "tok", "a")

	if _, err := remote.Done(ctx, "t", "T-1", "done note", nil, "a"); err == nil {
		t.Fatal("done: the guard must refuse a version the store does not carry")
	} else {
		wantGhost(t, err)
	}
}

// TestReadBackMoveGhost — the move verb's guard: the 200 claims the target
// status, the durable row does not carry it.
func TestReadBackMoveGhost(t *testing.T) {
	ctx := context.Background()
	stub := &ghostStub{
		row:      `{"id":1,"key":"T-1","board":"t","status":"in_progress","version":5}`,
		envelope: `{"id":1,"key":"T-1","board":"t","status":"done","version":6}`,
	}
	ts := httptest.NewServer(stub.handler())
	defer ts.Close()
	remote := api.NewRemote(ts.URL, "tok", "a")

	if _, err := remote.MoveTask(ctx, "t", "T-1", "done", "move note", nil, "a"); err == nil {
		t.Fatal("move: the guard must refuse a move the store does not back")
	} else {
		wantGhost(t, err)
	}
}

// TestReadBackPersisting — the persisting server (a real engine): the
// write lands, the re-read matches, the verb succeeds with the re-read
// row. This is the happy path the guard must NOT refuse.
func TestReadBackPersisting(t *testing.T) {
	dir := t.TempDir()
	srv, err := api.New(api.Config{
		Database: filepath.Join(dir, "readback.db"),
		Listen:   "127.0.0.1:0",
		Token:    itToken,
		Version:  "it",
		Agent:    itAgent,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ctx := context.Background()
	remote := api.NewRemote(ts.URL, itToken, itAgent)

	board, err := remote.CreateBoard(ctx, model.BoardSpec{
		Key: "rb", Name: "ReadBack", Prefix: "RB", Workflow: model.W1Default,
	}, itAgent)
	if err != nil {
		t.Fatalf("create board: %v", err)
	}
	tk, err := remote.CreateTask(ctx, board.Key, model.TaskSpec{Title: "read back"}, itAgent)
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	v := tk.Version
	// The move guard happy path: the write lands, the re-read matches,
	// MoveTask returns the re-read row (the guard must NOT refuse a
	// persisted write).
	st, err := remote.MoveTask(ctx, board.Key, tk.Key, "ready", "", &v, itAgent)
	if err != nil {
		t.Fatalf("move to ready (persisting): %v", err)
	}
	if st.Status != "ready" {
		t.Fatalf("re-read row status = %q, want ready", st.Status)
	}
	// Claim so the done gate's assignee law is satisfied.
	if _, err := remote.ClaimTask(ctx, board.Key, tk.Key, itAgent); err != nil {
		t.Fatalf("claim: %v", err)
	}
	// The done guard: the write lands and the re-read matches.
	done, err := remote.Done(ctx, board.Key, tk.Key, "evidence note", nil, itAgent)
	if err != nil {
		t.Fatalf("done (persisting): %v", err)
	}
	if done.Status != "done" {
		t.Fatalf("re-read row status = %q, want done", done.Status)
	}
}
