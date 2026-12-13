// SPDX-License-Identifier: AGPL-3.0-only

// health_test.go — the board health probe pins (LIA-465,
// docs/engine-features.md): healthy fixture, a corrupt DB (the LIA-255
// torn-page class), a seeded seq violation, the read-only law, and the
// verdict composition.
package logic

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// checkOf picks one check by name.
func checkOf(t *testing.T, rep *model.HealthReport, name string) model.HealthCheck {
	t.Helper()
	for _, c := range rep.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("check %q missing from report %+v", name, rep.Checks)
	return model.HealthCheck{}
}

// TestBoardHealthHealthy — a fixture board with a few events: all six
// checks ok, verdict healthy, the check names in order.
func TestBoardHealthHealthy(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.add(t, "one", nil)
	e.add(t, "two", nil)

	rep, err := e.core.BoardHealth(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("BoardHealth: %v", err)
	}
	if rep.Verdict != model.HealthVerdictHealthy {
		t.Fatalf("verdict = %q, want healthy (%+v)", rep.Verdict, rep.Checks)
	}
	if len(rep.Checks) != 6 {
		t.Fatalf("checks = %d, want 6", len(rep.Checks))
	}
	want := []string{model.HealthCheckDBIntegrity, model.HealthCheckEventLog,
		model.HealthCheckReaper, model.HealthCheckRetention, model.HealthCheckLiveness,
		model.HealthCheckVersionLag}
	for i, w := range want {
		if rep.Checks[i].Name != w {
			t.Fatalf("check[%d] = %q, want %q", i, rep.Checks[i].Name, w)
		}
		if rep.Checks[i].Status != model.HealthOK {
			t.Fatalf("check %q = %q, want ok (detail %s)", w, rep.Checks[i].Status, rep.Checks[i].Detail)
		}
	}
	// The version-lag check with no marker (the test core sets none):
	// ok — a deployment not yet stamped is not a degradation.
	if got := checkOf(t, rep, model.HealthCheckVersionLag); !strings.Contains(got.Detail, "no marker") {
		t.Fatalf("version-lag detail = %q, want 'no marker'", got.Detail)
	}
	// The reaper check on a test core (no serve goroutine): never ticked,
	// reported ok — not a failure.
	if got := checkOf(t, rep, model.HealthCheckReaper); !strings.Contains(got.Detail, "no tick yet") {
		t.Fatalf("reaper detail = %q, want 'no tick yet'", got.Detail)
	}
}

// TestBoardHealthReaperStale — a last tick beyond 2x cadence degrades
// the reaper check (and the verdict).
func TestBoardHealthReaperStale(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.add(t, "one", nil)
	// Relative to the FAKE clock (the test's now is 2026-01-01).
	e.core.lastReap.Store(e.clock.now.Add(-3 * ReapInterval).UnixNano())

	rep, err := e.core.BoardHealth(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("BoardHealth: %v", err)
	}
	if rep.Verdict != model.HealthVerdictDegraded {
		t.Fatalf("verdict = %q, want degraded", rep.Verdict)
	}
	got := checkOf(t, rep, model.HealthCheckReaper)
	if got.Status != model.HealthDegraded {
		t.Fatalf("reaper = %q, want degraded (%s)", got.Status, got.Detail)
	}
}

// TestBoardHealthCorruptDB — the LIA-255 torn-page class (valid header,
// a zeroed last page: only quick_check catches it): db-integrity
// degraded, verdict degraded.
func TestBoardHealthCorruptDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "corrupt.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	core := New(db)
	if _, err := core.CreateBoard(context.Background(), model.BoardSpec{
		Key: "t", Name: "t", Prefix: "T", Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create board: %v", err)
	}
	// A fixture table with a 1KB row: its page becomes the file's LAST
	// page (the store-level pin's exact recipe — the torn page is one
	// no Open query touches, so Open passes and only quick_check fails).
	if _, err := db.ExecContext(context.Background(), "CREATE TABLE integrity_fixture (i INTEGER PRIMARY KEY, blob BLOB)"); err != nil {
		t.Fatalf("fixture table: %v", err)
	}
	if _, err := db.ExecContext(context.Background(), "INSERT INTO integrity_fixture (blob) VALUES (?)", make([]byte, 1024)); err != nil {
		t.Fatalf("fixture row: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// Zero the file's LAST page (the store-level pin's exact corruption;
	// the header page stays intact, so Open passes and only quick_check
	// fails).
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	ps := int(uint16(data[16]))<<8 | int(data[17])
	if ps == 1 {
		ps = 65536
	}
	if len(data) < 2*ps {
		t.Fatalf("file too small (%d, page %d)", len(data), ps)
	}
	for i := 0; i < ps; i++ {
		data[len(data)-ps+i] = 0
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	db2, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen (must pass — the header is intact): %v", err)
	}
	defer db2.Close()
	core2 := New(db2)
	rep, err := core2.BoardHealth(context.Background(), "t")
	if err != nil {
		t.Fatalf("BoardHealth: %v", err)
	}
	if rep.Verdict != model.HealthVerdictDegraded {
		t.Fatalf("verdict = %q, want degraded", rep.Verdict)
	}
	got := checkOf(t, rep, model.HealthCheckDBIntegrity)
	if got.Status != model.HealthDegraded {
		t.Fatalf("db-integrity = %q, want degraded (%s)", got.Status, got.Detail)
	}
}

// TestBoardHealthEventLogViolation — a seeded lost tail (the high-water
// counter ahead of the live max: the newest event was lost but the
// allocator advanced — the torn-write class). A regressed counter does
// not seed: AppendEvent derives the next seq from max(counter, live
// max), so it self-heals on the next append. retention.Verify fails
// the lost tail; the probe degrades event-log and the verdict.
func TestBoardHealthEventLogViolation(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.add(t, "one", nil)
	e.add(t, "two", nil)
	// Advance the high-water counter past the live max (a lost newest
	// event).
	if _, err := e.core.db.ExecContext(e.ctx(),
		`UPDATE seq_meta SET value = 99 WHERE key = 'events_seq'`); err != nil {
		t.Fatalf("seed lost tail: %v", err)
	}

	rep, err := e.core.BoardHealth(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("BoardHealth: %v", err)
	}
	if rep.Verdict != model.HealthVerdictDegraded {
		t.Fatalf("verdict = %q, want degraded (%+v)", rep.Verdict, rep.Checks)
	}
	got := checkOf(t, rep, model.HealthCheckEventLog)
	if got.Status != model.HealthDegraded {
		t.Fatalf("event-log = %q, want degraded (%s)", got.Status, got.Detail)
	}
}

// TestBoardHealthReadOnly — the probe writes no board state: the event
// log is unchanged (count and high-water seq) after the call.
func TestBoardHealthReadOnly(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.add(t, "one", nil)
	snap := func() (int64, int64) {
		var n, max int64
		if err := e.core.db.QueryRowContext(e.ctx(),
			`SELECT COUNT(*), COALESCE(MAX(seq), 0) FROM events`).Scan(&n, &max); err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		return n, max
	}
	n1, m1 := snap()
	if _, err := e.core.BoardHealth(e.ctx(), e.board); err != nil {
		t.Fatalf("BoardHealth: %v", err)
	}
	if n2, m2 := snap(); n2 != n1 || m2 != m1 {
		t.Fatalf("probe wrote state: events %d->%d, max seq %d->%d", n1, n2, m1, m2)
	}
}

// TestBoardHealthVersionLag — the deploy-marker law: each
// branch pinned. The fixture's build identity is "test" (newEnv), so
// each case sets the version and the marker explicitly.
func TestBoardHealthVersionLag(t *testing.T) {
	cases := []struct {
		name    string
		version string
		marker  string
		want    string // model.HealthOK | model.HealthDegraded
		detail  string // substring the detail must carry
	}{
		{"no marker", "4e1593d1a2b3", "", model.HealthOK, "no marker"},
		{"matched", "4e1593d1a2b3", "4e1593d1a2b3", model.HealthOK, "is at main ref"},
		{"matched full-sha marker", "4e1593d1a2b3", "4e1593d1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7", model.HealthOK, "is at main ref"},
		{"release prefix matched", "v0.1.0+4e1593d1a2b3", "4e1593d1a2b3", model.HealthOK, "is at main ref"},
		{"dirty build matched", "4e1593d1a2b3-dirty", "4e1593d1a2b3", model.HealthOK, "is at main ref"},
		{"stale build", "4e1593d1a2b3", "c2967a648ef6", model.HealthDegraded, "lags main ref"},
		{"stale release build", "v0.1.0+4e1593d1a2b3", "c2967a648ef6", model.HealthDegraded, "lags main ref"},
		{"unverifiable build beside a marker", "dev", "4e1593d1a2b3", model.HealthDegraded, "no verifiable commit"},
		{"test build beside a marker", "test", "4e1593d1a2b3", model.HealthDegraded, "no verifiable commit"},
		{"malformed marker (typo)", "4e1593d1a2b3", "not-a-sha", model.HealthDegraded, "malformed main ref"},
		{"malformed marker (dirty)", "4e1593d1a2b3", "4e1593d1a2b3-dirty", model.HealthDegraded, "malformed main ref"},
		{"marker whitespace tolerated", "4e1593d1a2b3", " 4E1593D1A2B3 ", model.HealthOK, "is at main ref"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, model.W1Default)
			e.core.SetVersion(tc.version)
			e.core.SetMainRef(tc.marker)
			rep, err := e.core.BoardHealth(e.ctx(), e.board)
			if err != nil {
				t.Fatalf("BoardHealth: %v", err)
			}
			got := checkOf(t, rep, model.HealthCheckVersionLag)
			if got.Status != tc.want {
				t.Fatalf("version-lag = %q (detail %q), want %q", got.Status, got.Detail, tc.want)
			}
			if !strings.Contains(got.Detail, tc.detail) {
				t.Fatalf("detail = %q, want it to contain %q", got.Detail, tc.detail)
			}
			// The verdict follows the check: a degraded version-lag
			// degrades the board, a clean one does not.
			wantVerdict := model.HealthVerdictHealthy
			if tc.want == model.HealthDegraded {
				wantVerdict = model.HealthVerdictDegraded
			}
			if rep.Verdict != wantVerdict {
				t.Fatalf("verdict = %q, want %q (%+v)", rep.Verdict, wantVerdict, rep.Checks)
			}
		})
	}
}

// TestBuildSHA — the identity → commit extraction: the release prefix
// is stripped, a dirty suffix is stripped, a non-SHA is "".
func TestBuildSHA(t *testing.T) {
	cases := map[string]string{
		"":                          "",
		"dev":                       "",
		"test":                      "",
		"c2967a648ef6":              "c2967a648ef6",
		"c2967a648ef6-dirty":        "c2967a648ef6",
		"v0.1.0+c2967a648ef6":       "c2967a648ef6",
		"v0.1.0+c2967a648ef6-dirty": "c2967a648ef6",
		"4e1593d1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7": "4e1593d1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7",
		"short":        "",
		"ZZZZZZZZZZZZ": "", // hex only
	}
	for in, want := range cases {
		if got := buildSHA(in); got != want {
			t.Errorf("buildSHA(%q) = %q, want %q", in, got, want)
		}
	}
}
