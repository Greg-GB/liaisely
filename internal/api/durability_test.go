// SPDX-License-Identifier: AGPL-3.0-only

// durability_test.go — tests I4–I5 (plan §25.2):
//
//   - I4: restart durability. The server is SIGKILLed mid-claim (a hard
//     crash, no graceful shutdown): the claim survives (assignee + TTL),
//     the activity log is gapless across the crash, and long-poll replay
//     works on the restored server.
//
//   - I5: backup parity (plan P6). Stop → file copy → restore → export is
//     byte-identical to the golden. A fixed clock (the api.Config test
//     hook, wrapping core.SetClock) makes exported_at and liveness
//     deterministic, so the comparison is EXACT, not normalized.
//
// I4 runs the REAL binary (the crash must be a process crash, not an
// in-process reset); I5 runs two in-process servers on the same fixed
// clock.
package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// ---- the binary under test ----------------------------------------------------

// TestMain builds the liaisely binary once for the whole package (I4 needs
// a real process to SIGKILL). The build directory lives for the test run
// and is removed before exit.
func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "liaisely-it-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, "tempdir:", err)
		os.Exit(1)
	}
	cmd := exec.Command("go", "build", "-o", filepath.Join(tmp, "liaisely"), "./cmd/liaisely")
	cmd.Dir = filepath.Join("..", "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build: %v\n%s\n", err, out)
		os.RemoveAll(tmp)
		os.Exit(1)
	}
	binPath = filepath.Join(tmp, "liaisely")
	code := m.Run()
	os.RemoveAll(tmp)
	os.Exit(code)
}

var binPath string

// freePort reserves a loopback port (bound then released; the race window
// is acceptable for tests on a single host).
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

// serveProc starts `liaisely serve` as a real process on the given
// database and port, returning the process handle (the test kills the
// exact process it started). Structured logs go to a temp file.
func serveProc(t *testing.T, db string, port int) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(binPath, "serve",
		"--db", db,
		"--listen", fmt.Sprintf("127.0.0.1:%d", port),
		"--token", itToken,
		// Strict is the shipped default (LIA-161); this test's subject is
		// restart durability with one shared token, so it pins the legacy
		// mode explicitly rather than minting per-agent tokens here.
		"--strict-tokens=false",
	)
	logFile, err := os.Create(filepath.Join(t.TempDir(), "serve.log"))
	if err != nil {
		t.Fatalf("log file: %v", err)
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		t.Fatalf("start serve: %v", err)
	}
	t.Cleanup(func() {
		// If the process is still alive (the test crashed first), kill it.
		if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
			if cmd.Process != nil {
				cmd.Process.Kill()
			}
		}
		cmd.Wait()
		logFile.Close()
	})
	return cmd
}

// waitForHealth polls /healthz until the server answers (or the deadline).
func waitForHealth(t *testing.T, port int) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	url := fmt.Sprintf("http://127.0.0.1:%d/healthz", port)
	for time.Now().Before(deadline) {
		res, err := http.Get(url)
		if err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("server on port %d did not become healthy", port)
}

// rest performs one authenticated call against a live process.
func rest(t *testing.T, base, method, path string, agent string, body []byte) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, base+path, rdr)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+itToken)
	if agent != "" {
		req.Header.Set("X-Agent", agent)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return res.StatusCode, data
}

// eventSeqs returns the ordered seqs of a board's event log (timeout=0
// snapshot).
func eventSeqs(t *testing.T, base, board string) []int64 {
	t.Helper()
	st, data := rest(t, base, "GET", "/api/v1/events?since=0&timeout=0&board="+board, itAgent, nil)
	var ep model.EventsPage
	if st != http.StatusOK || json.Unmarshal(data, &ep) != nil {
		t.Fatalf("events: %d %s", st, data)
	}
	seqs := make([]int64, 0, len(ep.Items))
	for _, e := range ep.Items {
		seqs = append(seqs, e.Seq)
	}
	return seqs
}

// ---------------------------------------------------------------------------
// I4 — restart durability: SIGKILL mid-claim → restart.
// ---------------------------------------------------------------------------

func TestRestartDurability(t *testing.T) {
	db := filepath.Join(t.TempDir(), "durable.db")
	port := freePort(t)
	base := fmt.Sprintf("http://127.0.0.1:%d", port)

	// --- first life: build state, then a hard crash -------------------------
	cmd1 := serveProc(t, db, port)
	waitForHealth(t, port)

	st, data := rest(t, base, "POST", "/api/v1/boards", itAgent,
		jsonBody(t, map[string]any{"name": "Durable"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	st, data = rest(t, base, "POST", "/api/v1/boards/"+board.Key+"/tasks", itAgent,
		jsonBody(t, map[string]any{"title": "Survive the crash"}))
	var task model.Task
	if st != http.StatusCreated || json.Unmarshal(data, &task) != nil {
		t.Fatalf("create task: %d %s", st, data)
	}
	st, data = rest(t, base, "PATCH", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key, itAgent,
		jsonBody(t, map[string]any{"version": task.Version, "status": "ready"}))
	if st != http.StatusOK {
		t.Fatalf("move to ready: %d %s", st, data)
	}
	st, data = rest(t, base, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key+"/claim", "durant", nil)
	var cr model.ClaimResult
	if st != http.StatusOK || json.Unmarshal(data, &cr) != nil || cr.Task == nil || cr.Task.Status != "in_progress" {
		t.Fatalf("claim: %d %s", st, data)
	}
	// The durable log position BEFORE the crash.
	preSeqs := eventSeqs(t, base, board.Key)
	if len(preSeqs) == 0 {
		t.Fatalf("no events before the crash")
	}

	// SIGKILL: no graceful shutdown, the WAL is on disk as it was.
	if err := cmd1.Process.Kill(); err != nil {
		t.Fatalf("kill: %v", err)
	}
	if err := cmd1.Wait(); err == nil {
		t.Fatal("killed process must not exit cleanly")
	}

	// --- second life: the claim is intact, the log is gapless ----------------
	cmd2 := serveProc(t, db, port)
	waitForHealth(t, port)
	_ = cmd2

	st, data = rest(t, base, "GET", "/api/v1/boards/"+board.Key+"/tasks/"+task.Key, itAgent, nil)
	var fresh model.Task
	if st != http.StatusOK || json.Unmarshal(data, &fresh) != nil {
		t.Fatalf("get task after restart: %d %s", st, data)
	}
	if fresh.Status != "in_progress" || fresh.Assignee != "durant" || fresh.ClaimExpiresAt == nil {
		t.Fatalf("claim must survive the crash: status=%q assignee=%q ttl=%v",
			fresh.Status, fresh.Assignee, fresh.ClaimExpiresAt)
	}

	// The log is gapless across the crash: exactly the pre-crash seqs, in
	// order, no gaps, no duplicates.
	postSeqs := eventSeqs(t, base, board.Key)
	if len(postSeqs) != len(preSeqs) {
		t.Fatalf("event count changed across the crash: %v → %v", preSeqs, postSeqs)
	}
	seen := map[int64]bool{}
	for i, s := range postSeqs {
		if s != preSeqs[i] {
			t.Fatalf("seq mismatch at position %d: %d vs %d", i, s, preSeqs[i])
		}
		if seen[s] {
			t.Fatalf("duplicate seq %d", s)
		}
		seen[s] = true
	}

	// Long-poll replay works after the restart (re-poll from seq N-1).
	last := preSeqs[len(preSeqs)-1]
	st, data = rest(t, base, "GET", fmt.Sprintf("/api/v1/events?since=%d&timeout=0&board=%s", last-1, board.Key), itAgent, nil)
	var ep model.EventsPage
	if st != http.StatusOK || json.Unmarshal(data, &ep) != nil {
		t.Fatalf("replay after restart: %d %s", st, data)
	}
	if len(ep.Items) != 1 || ep.Items[0].Seq != last {
		t.Fatalf("replay must return the tail event: %+v", ep.Items)
	}
}

// ---------------------------------------------------------------------------
// I5 — backup parity: stop → file copy → restore → byte-identical export.
// ---------------------------------------------------------------------------

// fixedClock is the deterministic clock for the parity test (the
// api.Config test hook wraps core.SetClock, plan §25.2 I5).
type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time { return c.now }

func TestBackupParity(t *testing.T) {
	// Both servers see the SAME instant: exported_at and the derived
	// liveness flags are identical, so the exports must match byte-for-byte.
	clock := fixedClock{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	tmp := t.TempDir()
	dbA := filepath.Join(tmp, "parity-a.db")

	// --- golden: live board, export, clean stop ------------------------------
	srvA, err := api.New(api.Config{
		Database: dbA,
		Listen:   "127.0.0.1:0",
		Token:    itToken,
		Version:  "it",
		Clock:    clock,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New A: %v", err)
	}
	tsA := httptest.NewServer(srvA.Handler())

	st, data := rest(t, tsA.URL, "POST", "/api/v1/boards", itAgent,
		jsonBody(t, map[string]any{"name": "Parity"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	var tasks [2]model.Task
	for i := range tasks {
		st, data = rest(t, tsA.URL, "POST", "/api/v1/boards/"+board.Key+"/tasks", itAgent,
			jsonBody(t, map[string]any{"title": fmt.Sprintf("P%d", i)}))
		if st != http.StatusCreated || json.Unmarshal(data, &tasks[i]) != nil {
			t.Fatalf("create task %d: %d %s", i, st, data)
		}
	}
	// One claim + one mention: exercise the claim TTL, liveness, and the
	// event kinds the export must round-trip.
	st, data = rest(t, tsA.URL, "PATCH", "/api/v1/boards/"+board.Key+"/tasks/"+tasks[0].Key, itAgent,
		jsonBody(t, map[string]any{"version": tasks[0].Version, "status": "ready"}))
	if st != http.StatusOK {
		t.Fatalf("move ready: %d %s", st, data)
	}
	st, data = rest(t, tsA.URL, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+tasks[0].Key+"/claim", "bak", nil)
	if st != http.StatusOK {
		t.Fatalf("claim: %d %s", st, data)
	}
	st, data = rest(t, tsA.URL, "POST", "/api/v1/boards/"+board.Key+"/tasks/"+tasks[1].Key+"/comments", itAgent,
		jsonBody(t, map[string]any{"body": "hand off", "at": "bak"}))
	if st != http.StatusCreated {
		t.Fatalf("comment: %d %s", st, data)
	}

	st, golden := rest(t, tsA.URL, "GET", "/api/v1/export?board="+board.Key, itAgent, nil)
	if st != http.StatusOK {
		t.Fatalf("golden export: %d %s", st, golden)
	}
	// Clean stop: the store closes, the WAL is checkpointed into the file.
	tsA.Close()
	if err := srvA.Close(); err != nil {
		t.Fatalf("close A: %v", err)
	}

	// --- backup = file copy; restore = open the copy --------------------------
	dbB := filepath.Join(tmp, "parity-b.db")
	mustCopyFile(t, dbA, dbB)
	// The WAL sidecar (if any) travels with the main file: the restored
	// database replays exactly what the stopped server wrote.
	for _, suffix := range []string{"-wal", "-shm"} {
		if fi, err := os.Stat(dbA + suffix); err == nil && fi.Size() > 0 {
			mustCopyFile(t, dbA+suffix, dbB+suffix)
		}
	}

	srvB, err := api.New(api.Config{
		Database: dbB,
		Listen:   "127.0.0.1:0",
		Token:    itToken,
		Version:  "it",
		Clock:    clock,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New B: %v", err)
	}
	tsB := httptest.NewServer(srvB.Handler())
	defer tsB.Close()

	st, restored := rest(t, tsB.URL, "GET", "/api/v1/export?board="+board.Key, itAgent, nil)
	if st != http.StatusOK {
		t.Fatalf("restored export: %d %s", st, restored)
	}
	if !bytes.Equal(golden, restored) {
		t.Fatalf("backup parity broken:\ngolden:   %s\nrestored: %s", golden, restored)
	}
}

func mustCopyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}
