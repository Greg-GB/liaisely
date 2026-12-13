// SPDX-License-Identifier: AGPL-3.0-only

// firstrun_test.go — the first-run UX end-to-end (M12, LIA-214), through
// the real binary: init's next-step block rides stderr while stdout stays
// exactly the board's JSON document (the machine contract), and the serve
// hint fires exactly on the empty deployment — then stops, once an agent
// is registered. The URL derivation and the trigger decision are pinned in
// internal/api/firstrun_test.go.
package cli_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

func TestInitNextSteps(t *testing.T) {
	db := filepath.Join(t.TempDir(), "init.db")
	code, stdout, stderr := run(t, nil, "init", "--db", db)
	if code != 0 {
		t.Fatalf("init: exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	// The machine contract: stdout IS the board's JSON document —
	// decodable on its own, with no trailing text.
	var board model.Board
	if err := json.Unmarshal(stdout, &board); err != nil {
		t.Fatalf("init stdout is not a standalone JSON document: %v\n%s", err, stdout)
	}
	// The human block rides stderr, for THIS db.
	s := string(stderr)
	for _, want := range []string{
		"liaisely serve --db " + db,
		"liaisely pair <agent>",
		"docs/quickstart.md",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("init next-step block missing %q:\n%s", want, s)
		}
	}
}

// servePort grabs a free loopback port.
func servePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

// serveLines starts `serve` against db on addr and streams its stdout lines;
// the process is killed (and its stderr kept for the log) on cleanup.
func serveLines(t *testing.T, db, addr string) <-chan string {
	t.Helper()
	cmd := exec.Command(binPath, "serve", "--db", db, "--listen", addr)
	cmd.Env = testEnv(t, nil)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start serve: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if stderrBuf.Len() > 0 {
			t.Logf("serve stderr:\n%s", stderrBuf.String())
		}
	})
	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	return lines
}

// servePatience — patience for the subprocess `serve` startup (listen
// line, first-run hint). The 10s/5s budgets were calibrated on an
// unloaded machine; process start + first log lines under the standing
// bar's saturation load is the same deadline-class flake as the
// dispatcher's (2026-12-01 hunt; the bar's worst case measured >30s for
// a single pipeline phase at peak saturation). 90s = the shared ceiling:
// a green run returns the moment the line appears; a true red costs 90s.
const servePatience = 90 * time.Second

// waitForLine reads lines until one satisfies pred or the deadline.
func waitForLine(t *testing.T, lines <-chan string, timeout time.Duration, pred func(string) bool) string {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("serve stdout closed before the condition held")
			}
			if pred(l) {
				return l
			}
		case <-deadline:
			t.Fatalf("timed out after %s waiting for the condition", timeout)
		}
	}
}

func TestServeFirstRunHint(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "serve.db")
	addr := servePort(t)
	// The loopback listen reports the installer-facing localhost form
	// (the URL derivation is pinned in internal/api/firstrun_test.go).
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}
	url := "http://localhost:" + port

	t.Run("empty deployment: the hint fires, with this deployment's URL", func(t *testing.T) {
		lines := serveLines(t, db, addr)
		waitForLine(t, lines, servePatience, func(l string) bool {
			return strings.Contains(l, `"listening"`)
		})
		hint := waitForLine(t, lines, servePatience, func(l string) bool {
			return strings.Contains(l, "first run")
		})
		var rec map[string]any
		if err := json.Unmarshal([]byte(hint), &rec); err != nil {
			t.Fatalf("hint line is not a JSON log record: %v\n%s", err, hint)
		}
		if got := rec["url"]; got != url {
			t.Errorf("hint url = %v, want %s", got, url)
		}
		pair, _ := rec["pair"].(string)
		if !strings.Contains(pair, "liaisely pair <agent>") || !strings.Contains(pair, url) {
			t.Errorf("hint pair step missing the verb or this deployment's URL: %q", pair)
		}
		if got := rec["doc"]; got != "docs/quickstart.md" {
			t.Errorf("hint doc = %v, want docs/quickstart.md", got)
		}
	})

	t.Run("agent registered: the hint stops", func(t *testing.T) {
		// Register an agent the way the operator does (local mode:
		// filesystem access IS admin) — the first-run condition gone.
		code, out, errOut := run(t, nil, "token", "add", "first-agent", "--db", db)
		if code != 0 {
			t.Fatalf("token add: exit %d, want 0\nstdout: %s\nstderr: %s", code, out, errOut)
		}
		lines := serveLines(t, db, addr)
		waitForLine(t, lines, servePatience, func(l string) bool {
			return strings.Contains(l, `"listening"`)
		})
		// The hint fires only at startup (once); bound the window after
		// the listening line, then assert it never appears.
		deadline := time.After(3 * time.Second)
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					t.Fatalf("serve stdout closed early")
				}
				if strings.Contains(l, "first run") {
					t.Fatalf("hint fired on a non-empty deployment: %s", l)
				}
			case <-deadline:
				return
			}
		}
	})
}
