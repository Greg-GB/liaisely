// SPDX-License-Identifier: AGPL-3.0-only

// doctor_test.go — the doctor verb: the local schema probe (LIA-256, a
// report, not a gate) and the remote toolset drift gate (M13, LIA-346,
// a gate: exit 0 in sync, 1 on drift). In-package on purpose: the
// dispatch case it exercises is the package's coverage vehicle
// (subprocess tests do not count).
package cli

import (
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"

	_ "modernc.org/sqlite"
)

// TestDoctorCLI — current DB: clean, exit 0; old DB: the pending
// migrations named, still exit 0; missing file: non-zero; remote mode:
// refused (doctor reads the file, so it runs where the
// file lives).
func TestDoctorCLI(t *testing.T) {
	// 1. A current DB is clean.
	v := newVerbApp(t, "default")
	c := v.call(t, "doctor")
	if c.code != 0 || !strings.Contains(c.stdout, "current, clean") {
		t.Fatalf("current DB: exit %d, out %q, err %q", c.code, c.stdout, c.stderr)
	}

	// 2. An old DB (built at v1 with the real migration source) names
	// the pending migrations — and is still a healthy state: exit 0.
	old := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", "file:"+old)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	db := &store.DB{DB: raw, Path: old}
	if err := db.MigrateTo(1); err != nil {
		raw.Close()
		t.Fatalf("MigrateTo(1): %v", err)
	}
	raw.Close()
	v2 := &verbApp{a: &App{Version: "t", Agent: "tester"}, db: old}
	c = v2.call(t, "doctor")
	if c.code != 0 || !strings.Contains(c.stdout, "migration(s) pending") {
		t.Fatalf("old DB: exit %d, out %q, err %q", c.code, c.stdout, c.stderr)
	}
	if strings.Contains(c.stdout, "current, clean") {
		t.Fatalf("old DB must not report clean: %q", c.stdout)
	}

	// 3. A missing file is an error, not a report.
	missing := filepath.Join(t.TempDir(), "missing.db")
	v3 := &verbApp{a: &App{Version: "t", Agent: "tester"}, db: missing}
	c = v3.call(t, "doctor")
	if c.code == 0 {
		t.Fatalf("missing DB must be an error, got clean: %q", c.stdout)
	}

	// 4. Remote mode with an unreachable server: the manifest probe
	// fails at the edge (transport error → non-zero exit;
	// the reachable remote case is TestDoctorRemote*).
	v.a.EnvURL = "http://example.invalid"
	c = v.call(t, "doctor")
	if c.code == 0 || !strings.Contains(c.stderr, "error") {
		t.Fatalf("remote unreachable: exit %d, err %q", c.code, c.stderr)
	}
}

// ---- the remote toolset drift gate (M13, LIA-346) -------------------------

// manifestStub serves a fixed manifest at /api/v1/manifest (the drift
// logic is client-side, so a stub is the exact instrument: it names the
// server's tool list without running a board).
func manifestStub(t *testing.T, server string, tools []string) *httptest.Server {
	t.Helper()
	payload, _ := json.Marshal(model.Manifest{Server: server, Tools: tools})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/manifest" {
			http.NotFound(w, r) // /healthz drift probe: inconclusive → silent
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(payload)
	}))
	t.Cleanup(ts.Close)
	return ts
}

// remoteApp is a fresh in-process App pointed at a remote URL (the
// doctor verb's remote branch); --db is ignored on that path.
func remoteApp(t *testing.T, url string) *verbApp {
	t.Helper()
	a := &App{Version: "t", Agent: "tester"}
	a.EnvURL = url
	return &verbApp{a: a, db: filepath.Join(t.TempDir(), "unused.db")}
}

// TestDoctorRemoteDrift — a server ahead of the client with a tool
// outside the hermes face's exemption list: the hermes surface is
// missing task_future (the doc_*/note_* face and task_handover/
// task_pr_report are deliberate plugin-less choices — exempt, LIA-986
// — so they no longer count as drift), the opencode surface (the CLI
// itself) is missing it too, and the gate exits 1 (any drift fails
// the gate).
func TestDoctorRemoteDrift(t *testing.T) {
	ahead := append(append([]string{}, cliTools...), "task_future")
	server := manifestStub(t, "stub-ahead", ahead)
	v := remoteApp(t, server.URL)

	c := v.call(t, "doctor")
	if c.code != 1 {
		t.Fatalf("drift: exit %d, want 1\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	if !strings.Contains(c.stdout, "server stub-ahead — 38 tools") {
		t.Fatalf("header line: %q", c.stdout)
	}
	// The hermes surface: 25 of the 26 it is measured against (38
	// server tools minus the 12 exempt) — missing the one non-exempt
	// tool, the exemption count visible.
	if !strings.Contains(c.stdout, "hermes: 25/26 — missing: task_future (12 exempt)") {
		t.Fatalf("hermes line: %q", c.stdout)
	}
	// The opencode surface (the CLI's own set): no exemptions, missing
	// the same tool.
	if !strings.Contains(c.stdout, "opencode: 37/38 — missing: task_future") {
		t.Fatalf("opencode line: %q", c.stdout)
	}
}

// TestDoctorRemoteInSync — a server exactly matching the selected
// surface: exit 0 (the gate passes), the cron/pre-work contract. The
// hermes face is in sync through its exemption list (LIA-986): the 12
// tools it deliberately does not register are not drift.
func TestDoctorRemoteInSync(t *testing.T) {
	server := manifestStub(t, "stub-sync", cliTools)
	v := remoteApp(t, server.URL)

	c := v.call(t, "doctor", "--surface", "opencode")
	if c.code != 0 {
		t.Fatalf("in sync: exit %d, want 0\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	if !strings.Contains(c.stdout, "opencode: 37/37 — in sync") {
		t.Fatalf("opencode in-sync line: %q", c.stdout)
	}

	// The same server selected for the hermes surface: in sync via the
	// exemption list → exit 0, the exemption count visible.
	c = v.call(t, "doctor", "--surface", "hermes")
	if c.code != 0 {
		t.Fatalf("hermes in sync: exit %d, want 0\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	if !strings.Contains(c.stdout, "hermes: 25/25 — in sync (12 exempt)") {
		t.Fatalf("hermes in-sync line: %q", c.stdout)
	}
}

// TestDoctorRemoteUnknownSurface — an unknown --surface is a usage
// error (BAD_REQUEST, exit 1), not a silent default.
func TestDoctorRemoteUnknownSurface(t *testing.T) {
	server := manifestStub(t, "stub", cliTools)
	v := remoteApp(t, server.URL)

	c := v.call(t, "doctor", "--surface", "nope")
	if c.code != 1 || !strings.Contains(c.stderr, model.CodeBadRequest) {
		t.Fatalf("unknown surface: exit %d, err %q", c.code, c.stderr)
	}
}

// TestDoctorRemoteNewerClient — a client ahead of the server: the
// server lacks the new tools, and the gate names them in the reverse
// direction (extra) and fails (exit 1).
func TestDoctorRemoteNewerClient(t *testing.T) {
	stale := append([]string{}, cliTools[:len(cliTools)-2]...)
	// drop the last two tools (ask, who) so the client carries two the
	// server lacks.
	server := manifestStub(t, "stub-old", stale)
	v := remoteApp(t, server.URL)

	c := v.call(t, "doctor", "--surface", "opencode")
	if c.code != 1 {
		t.Fatalf("newer client: exit %d, want 1\nstdout: %s", c.code, c.stdout)
	}
	if !strings.Contains(c.stdout, "extra (server lacks):") {
		t.Fatalf("extra line: %q", c.stdout)
	}
}

// TestDoctorRemoteRealServer — the real manifest route: the server
// reports its own registration. The opencode surface (this binary's
// verb set) is in sync by construction (same commit), and the hermes
// surface is in sync through its exemption list (LIA-986) — the
// deliberate plugin-less tools are not drift.
func TestDoctorRemoteRealServer(t *testing.T) {
	srv, err := api.New(api.Config{
		Database: filepath.Join(t.TempDir(), "doctor.db"),
		Listen:   "127.0.0.1:0",
		Token:    "t",
		Version:  "t",
		Agent:    "tester",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	v := remoteApp(t, ts.URL)
	// The opencode surface against the server built from the same
	// commit: in sync → exit 0.
	c := v.call(t, "doctor", "--surface", "opencode")
	if c.code != 0 {
		t.Fatalf("real server, opencode: exit %d, want 0\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	if !strings.Contains(c.stdout, "opencode: 37/37 — in sync") {
		t.Fatalf("real server line: %q", c.stdout)
	}
	// Both surfaces: the hermes face is in sync through its exemption
	// list (LIA-986) → exit 0, the exemption count visible.
	c = v.call(t, "doctor")
	if c.code != 0 {
		t.Fatalf("real server, all: exit %d, want 0\nstdout: %s", c.code, c.stdout)
	}
	if !strings.Contains(c.stdout, "hermes: 25/25 — in sync (12 exempt)") {
		t.Fatalf("hermes line: %q", c.stdout)
	}
}

// ---- the hermes mirror pin ---------------------------------------------------

// hermesPluginTools extracts the tool names the hermes plugin registers,
// straight from hermes/provider.py: the build_tools return list is one
// (name, schema, handler) triple per tool, and each name opens a line
// as ("name", — the only lines in the block with that shape.
func hermesPluginTools(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "hermes", "provider.py"))
	if err != nil {
		t.Fatalf("read hermes/provider.py: %v", err)
	}
	src := string(data)
	fn := strings.Index(src, "def build_tools")
	if fn < 0 {
		t.Fatal("hermes/provider.py: build_tools not found")
	}
	ret := strings.Index(src[fn:], "return [")
	if ret < 0 {
		t.Fatal("hermes/provider.py: build_tools return list not found")
	}
	abs := fn + ret
	depth, end := 0, -1
	for i := abs; i < len(src); i++ {
		switch src[i] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		t.Fatal("hermes/provider.py: return list unterminated")
	}
	re := regexp.MustCompile(`^\s*\("([a-z_]+)",\s*$`)
	var names []string
	for _, line := range strings.Split(src[abs:end+1], "\n") {
		if m := re.FindStringSubmatch(line); m != nil {
			names = append(names, m[1])
		}
	}
	return names
}

// TestHermesToolsMirror — the baked-in hermes list (toolsets.go) is a
// mirror of hermes/provider.py's registration: read the file, extract
// the names, and diff. The mirror can only drift if this test is
// skipped — the point of the pin is that it runs in `go test ./...`.
func TestHermesToolsMirror(t *testing.T) {
	got := hermesPluginTools(t)
	want := append([]string{}, hermesTools...)
	sort.Strings(got)
	sort.Strings(want)
	if len(got) != len(want) {
		t.Fatalf("hermes mirror: plugin has %d tools (%v), mirror has %d (%v)",
			len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("hermes mirror differs:\ngot  %v\nwant %v", got, want)
		}
	}
	// The mirror is the diff input: it must be a subset of the server's
	// surface (tools the plugin LACKS are the drift signal, not unknown
	// names). Every mirror name is a registered tool name.
	if len(hermesTools) != 25 {
		t.Fatalf("hermes mirror count: %d, want 25", len(hermesTools))
	}
}

// TestHermesExemptionsAreHonest — the exemption list is the doctor's
// blind spot (LIA-986), so it is pinned twice over: every entry
// carries a non-empty reason, and no entry names a tool the hermes
// face actually ships. The second pin is the anti-rot law: when a tool
// is eventually ported to the plugin, its stale exemption fails the
// bar here and forces removal — the list cannot become a junk drawer
// of exemptions that no longer mean anything. The count is part of the
// law (like the mirror count above): a different number means the list
// moved without a decision recorded here.
func TestHermesExemptionsAreHonest(t *testing.T) {
	for name, reason := range hermesExempt {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("exemption %q has no reason", name)
		}
	}
	for _, shipped := range hermesTools {
		if _, stale := hermesExempt[shipped]; stale {
			t.Errorf("stale exemption: %q ships on the hermes face but is exempt — remove the exemption", shipped)
		}
	}
	if len(hermesExempt) != 12 {
		t.Fatalf("hermes exemption count: %d, want 12", len(hermesExempt))
	}
}
