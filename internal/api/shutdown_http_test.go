// SPDX-License-Identifier: AGPL-3.0-only

// shutdown_http_test.go — the shutdown seam over real HTTP (the SIGTERM
// clean-shutdown fix): a held long-poll wakes when the pool releases —
// the wait loop returns the committed snapshot as a SUCCESS (the wait
// contract's own exit) — the drain is prompt, and a long-poll arriving
// after the release never joins the drain (admission refuses; the
// waiter degrades to the snapshot branch, the same path a full cap
// takes). The pool-level discipline (attach/releaseAll/idempotence) is
// pinned in waiterpool_test.go; this file pins the WIRING: the handler
// attaches the wait context's cancel, and the release reaches the held
// connection with a clean 200. The defect this pins shut: every redeploy
// used to end in SIGKILL because a 55 s hold outlived the 10 s
// stop-signal window — Shutdown drains in-flight requests and never
// cancels their contexts.
package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

const shutdownTestToken = "shutdown-token"

// A held long-poll drains when the shutdown seam fires, and a
// post-release long-poll degrades to the snapshot instead of joining the
// drain.
func TestShutdownReleasesHeldLongPoll(t *testing.T) {
	srv, err := New(Config{
		// The limiters are always on; this suite drives a handful of
		// requests from one token — their subject is the shutdown seam,
		// not the limiters (the itEnv pattern).
		RateLimit: &RateLimit{Capacity: 1_000_000, RefillPerMin: 1_000_000,
			TokenCapacity: 1_000_000, TokenRefillPerMin: 1_000_000},
		Database: filepath.Join(t.TempDir(), "shutdown.db"),
		Listen:   "127.0.0.1:0", // not dialed: Handler() is served by httptest
		Token:    shutdownTestToken,
		Version:  "shutdown-test",
		Agent:    "shutdown-test",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	// 1. Hold a long-poll: the global scope, a wait far longer than the
	//    test's patience. The request's own deadline is the safety net
	//    if the seam regresses (the wait must never hold past it).
	heldCtx, heldCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer heldCancel()
	heldReq, err := http.NewRequestWithContext(heldCtx, "GET", ts.URL+"/api/v1/events?timeout=25", nil)
	if err != nil {
		t.Fatalf("build held request: %v", err)
	}
	heldReq.Header.Set("Authorization", "Bearer "+shutdownTestToken)
	type heldResult struct {
		resp *http.Response
		err  error
	}
	resCh := make(chan heldResult, 1) // buffered: the goroutine never blocks the test
	go func() {
		resp, err := http.DefaultClient.Do(heldReq)
		resCh <- heldResult{resp, err}
	}()

	// 2. Wait until the waiter is admitted AND attached — the release
	//    registered — so the drain below exercises the full path
	//    (admission → attach → release), not the late-attach race.
	attached := func() bool {
		srv.waiters.mu.Lock()
		defer srv.waiters.mu.Unlock()
		for e := range srv.waiters.entries {
			if e.release != nil {
				return true
			}
		}
		return false
	}
	deadline := time.Now().Add(5 * time.Second)
	for !attached() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !attached() {
		t.Fatal("the long-poll never attached its release (gauge stuck)")
	}

	// 3. The shutdown seam: every held waiter wakes. The wait loop's
	//    cancellation exit returns the committed snapshot as a success —
	//    a 200 with an empty page on a fresh store, promptly.
	start := time.Now()
	srv.waiters.releaseAll()
	var hr heldResult
	select {
	case hr = <-resCh:
	case <-time.After(10 * time.Second):
		t.Fatal("the held long-poll did not drain after releaseAll")
	}
	elapsed := time.Since(start)
	if hr.err != nil {
		t.Fatalf("held long-poll: %v", hr.err)
	}
	if hr.resp.StatusCode != http.StatusOK {
		t.Fatalf("held long-poll: status %d, want 200 (the wait contract's exit is a success)", hr.resp.StatusCode)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("drain took %v — the release must wake the wait at once", elapsed)
	}
	var page model.EventsPage
	body, _ := io.ReadAll(hr.resp.Body)
	hr.resp.Body.Close()
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("decode drained page: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("fresh store: the drained page must be empty, got %d items", len(page.Items))
	}

	// 4. A long-poll arriving after the release: admission refuses — it
	//    degrades to the snapshot and returns at once (a waiter becomes
	//    a poller, never a queue; the drain gains no new hold).
	start2 := time.Now()
	req2, _ := http.NewRequest("GET", ts.URL+"/api/v1/events?timeout=25", nil)
	req2.Header.Set("Authorization", "Bearer "+shutdownTestToken)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("post-release long-poll: %v", err)
	}
	defer resp2.Body.Close()
	io.Copy(io.Discard, resp2.Body)
	if d := time.Since(start2); d > 5*time.Second {
		t.Fatalf("post-release long-poll held for %v — a released pool must degrade to the snapshot", d)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("post-release long-poll: status %d, want 200", resp2.StatusCode)
	}

	// 5. The waiter gauge is back to zero: the drained waiter left
	//    cleanly (the deferred leave ran; the entry was already cleared).
	if n := srv.eventWaiters.Load(); n != 0 {
		t.Fatalf("eventWaiters gauge = %d after the drain, want 0", n)
	}
}
