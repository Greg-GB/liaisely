// SPDX-License-Identifier: AGPL-3.0-only

// waitercap_http_test.go — the long-poll waiter cap (LIA-254) over the
// wire: a board scope at its cap serves the next waiter the immediate
// snapshot of what is already committed (the timeout is ignored — a
// waiter degrades to a poller, never a queue), and non-waiters on the
// board are never blocked behind the held connections (a pinned bound
// under a full cap). The cap is tuned small (2) via Config.WaiterCap;
// the pool's unit discipline is pinned in waiterpool_test.go.
package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// waitersAttached polls the lia_longpoll_waiters gauge (G4, LIA-263)
// until it reads want or the deadline passes.
func waitersAttached(t *testing.T, e *itEnv, want string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		st, body := e.do(t, http.MethodGet, "/metrics", itHeaders(itAgent), nil)
		if st == http.StatusOK && strings.Contains(string(body), "lia_longpoll_waiters "+want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("lia_longpoll_waiters never read %q within %v", want, within)
}

// TestWaiterCapDegrade — the LIA-254 acceptance: with the board scope at
// its cap (2 held long-polls), the next waiter gets the immediate
// snapshot instead of a hold — a timeout=10 request returns in well
// under the 10 s it would have held — and a non-waiter request on the
// board completes without touching a held connection.
func TestWaiterCapDegrade(t *testing.T) {
	e := newItEnvTuned(t, 1_000_000, 1_000_000, 2) // large token bounds; cap 2
	makeBoardTask(t, e)                            // committed events (board + task)
	const bkey = "tokb"
	// since=999999 is past the end: a held waiter finds nothing new and
	// holds until its timeout (the TestMetricsLongpollWaiters pattern).
	eventsPath := "/api/v1/events?board=" + bkey + "&since=999999&timeout=3"

	// Fill the board scope with 2 held waiters.
	for i := 0; i < 2; i++ {
		go func() {
			e.do(t, http.MethodGet, eventsPath, itHeaders(itAgent), nil)
		}()
	}
	waitersAttached(t, e, "2", 2*time.Second)

	// The 3rd waiter DEGRADES: timeout=10 must come back in a fraction
	// of a second (the snapshot of what is committed), with 200 and the
	// already-committed events — a held waiter would have blocked ~10 s.
	start := time.Now()
	st, data, _ := e.doGetHeader(t, "/api/v1/events?board="+bkey+"&since=0&timeout=10", itHeaders(itAgent))
	elapsed := time.Since(start)
	if st != http.StatusOK {
		t.Fatalf("degraded waiter: %d %s", st, data)
	}
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("degraded body is not an events page: %v\n%s", err, data)
	}
	if len(page.Items) == 0 {
		t.Fatalf("the snapshot must carry what is already committed: %s", data)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("the degraded waiter took %v — it was held, not served the snapshot", elapsed)
	}

	// Non-waiter bound (the acceptance pin): under a FULL cap, a plain
	// request on the board completes without waiting on a held
	// connection.
	start = time.Now()
	st, data = e.do(t, http.MethodGet, "/api/v1/boards", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("non-waiter under a full cap: %d %s", st, data)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("a non-waiter under a full cap took %v — a held connection blocked it", elapsed)
	}

	// When the held waiters time out (3 s), a new waiter is admitted
	// again: the cap is released, not sticky. A short-timeout waiter
	// (1 s) — it attaches, proves the admission, and completes before
	// the test returns (no goroutine outlives the server).
	waitersAttached(t, e, "0", 6*time.Second)
	go func() {
		e.do(t, http.MethodGet, "/api/v1/events?board="+bkey+"&since=999999&timeout=1", itHeaders(itAgent), nil)
	}()
	waitersAttached(t, e, "1", 2*time.Second) // admitted: the cap was released
	waitersAttached(t, e, "0", 6*time.Second) // and the waiter completes
}
