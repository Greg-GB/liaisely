// SPDX-License-Identifier: AGPL-3.0-only

// wait_test.go — the `wait` verb's contract (LIA-187): one bounded
// long-poll of the activity log, the CLI-side equivalent of the MCP
// event_wait tool. Pins: the timeout ceiling (0..55, matching the MCP
// face), the zero-timeout snapshot, the bounded block with an empty
// window (returns at the timeout, never busy-polls), and the return
// shape (NDJSON events + the final last_seq meta line, as in `log`).
package cli_test

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestWaitContract(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "wait.db")
	if code, out, errb := run(t, nil, "init", "--db", db); code != 0 {
		t.Fatalf("init: exit %d\nstdout: %s\nstderr: %s", code, out, errb)
	}

	// The board key init created — the scoped assertions need it.
	var boards []struct {
		Key string `json:"key"`
	}
	runOK(t, nil, &boards, "board", "list", "--db", db)
	if len(boards) == 0 {
		t.Fatal("board list: no boards after init")
	}
	key := boards[0].Key

	// 1. The ceiling is law: 55 is the max (the MCP face says the same).
	if code, _, errb := run(t, nil, "wait", "--db", db, "--timeout", "56"); code == 0 {
		t.Fatal("wait --timeout 56: exit 0, want non-zero (ceiling is 55)")
	} else if !strings.Contains(string(errb), "0..55") {
		t.Fatalf("wait --timeout 56: stderr %q must carry the 0..55 ceiling", errb)
	}

	// 2. Zero timeout = snapshot: immediate, events since 0, meta last.
	code, out, errb := run(t, nil, "wait", "--db", db, "--since", "0", "--timeout", "0")
	if code != 0 {
		t.Fatalf("wait --timeout 0: exit %d\nstdout: %s\nstderr: %s", code, out, errb)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		t.Fatalf("wait: want events + last_seq meta line, got %d line(s): %s", len(lines), out)
	}
	var meta struct {
		Meta string `json:"meta"`
		Seq  int64  `json:"seq"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &meta); err != nil || meta.Meta != "last_seq" {
		t.Fatalf("wait: final line %q must be the last_seq meta line", lines[len(lines)-1])
	}
	last := meta.Seq
	if last <= 0 {
		t.Fatalf("wait: last_seq %d, want > 0 (init emits events)", last)
	}

	// 3. The bound is the contract: a cursor at the tip and nothing new →
	//    the verb blocks ~2s (it long-polls, it does not spin) and returns
	//    the empty window with the unchanged last_seq.
	start := time.Now()
	code, out, errb = run(t, nil, "wait", "--db", db, "--since", strconv.FormatInt(last, 10), "--timeout", "2")
	blocked := time.Since(start)
	if code != 0 {
		t.Fatalf("wait (empty window): exit %d\nstdout: %s\nstderr: %s", code, out, errb)
	}
	if blocked < 1500*time.Millisecond {
		t.Fatalf("wait: returned after %s — it did not wait the 2s bound", blocked)
	}
	if blocked > 10*time.Second {
		t.Fatalf("wait: blocked %s — it exceeded the 2s bound", blocked)
	}
	lines = strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 1 {
		t.Fatalf("wait (empty window): want only the last_seq meta line, got %d line(s): %s", len(lines), out)
	}
	var meta2 struct {
		Seq int64 `json:"seq"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &meta2); err != nil {
		t.Fatalf("wait (empty window): cannot parse meta line %q: %v", lines[0], err)
	}
	if meta2.Seq != last {
		t.Fatalf("wait (empty window): last_seq %d, want %d (unchanged)", meta2.Seq, last)
	}

	// 4. --board scopes the window the same way log does: the default board
	//    sees the init events, an unknown board sees an empty window.
	code, out, _ = run(t, nil, "wait", "--db", db, "--board", key, "--since", "0", "--timeout", "0")
	if code != 0 {
		t.Fatalf("wait --board %s: exit %d, stdout %s", key, code, out)
	}
	if n := len(strings.Split(strings.TrimSpace(string(out)), "\n")); n < 2 {
		t.Fatalf("wait --board %s: want events + meta, got %d line(s)", key, n)
	}
	code, out, errb = run(t, nil, "wait", "--db", db, "--board", "no-such-board", "--since", "0", "--timeout", "0")
	if code != 0 {
		t.Fatalf("wait --board no-such-board: exit %d\nstdout: %s\nstderr: %s", code, out, errb)
	}
	lines = strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 1 {
		t.Fatalf("wait --board no-such-board: want only the last_seq meta line, got %d line(s): %s", len(lines), out)
	}
}
