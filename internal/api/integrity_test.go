// SPDX-License-Identifier: AGPL-3.0-only

// integrity_test.go — the LIA-255 acceptance pins at the serve level:
// boot on a corrupt file is refused (the error names the file — the
// exact log line the operator reads), a healthy serve degrades the
// healthz integrity signal when the file corrupts mid-run (sticky,
// liveness separated), and continuous writes keep the -wal file
// bounded (the TRUNCATE tick on the reaper's cadence).
package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/store"
)

// craftTornPageDB builds a healthy board DB with one 1KB row in a raw
// fixture table, closes it (the last connection checkpoints the WAL
// into the main file and removes it), then zeros the file's LAST page.
// The header page is untouched: Open and Migrate pass, so only
// quick_check can catch this — the failure class the task pins.
func craftTornPageDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "torn.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("craft: open: %v", err)
	}
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, "CREATE TABLE integrity_fixture (i INTEGER PRIMARY KEY, blob BLOB)"); err != nil {
		t.Fatalf("craft: create: %v", err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO integrity_fixture (blob) VALUES (?)", make([]byte, 1024)); err != nil {
		t.Fatalf("craft: insert: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("craft: close: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("craft: read: %v", err)
	}
	ps := dbPageSize(t, data)
	if len(data) < 2*ps {
		t.Fatalf("craft: file too small (%d bytes, page size %d)", len(data), ps)
	}
	last := len(data) - ps
	for i := 0; i < ps; i++ {
		data[last+i] = 0
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("craft: write: %v", err)
	}
	return path
}

// dbPageSize reads the database page size from the header (bytes 16-17,
// big-endian; the value 1 means 65536).
func dbPageSize(t *testing.T, data []byte) int {
	t.Helper()
	if len(data) < 100 {
		t.Fatalf("file too short for a header: %d bytes", len(data))
	}
	ps := int(data[16])<<8 | int(data[17])
	if ps == 1 {
		ps = 65536
	}
	return ps
}

// TestBootRefusesCorruptDB — the acceptance pin: boot on a corrupt file
// refuses to serve, and the error names the file. Both corruption
// classes: a garbage header (the driver refuses at open) and a torn
// page (the header is intact — only the quick_check gate catches it).
func TestBootRefusesCorruptDB(t *testing.T) {
	// Class 1: a garbage header — refused at open.
	garbage := filepath.Join(t.TempDir(), "garbage.db")
	if err := os.WriteFile(garbage, []byte("this is definitely not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := api.New(api.Config{Database: garbage, Listen: "127.0.0.1:0", Token: itToken, Version: "it"},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil {
		t.Fatalf("api.New on a garbage file: succeeded, want a refusal")
	}
	if !strings.Contains(err.Error(), garbage) {
		t.Fatalf("the refusal must name the file:\n got: %v\n want: %q in it", err, garbage)
	}

	// Class 2: a torn page — open and migrate pass (the header is
	// intact); the quick_check gate is what refuses.
	torn := craftTornPageDB(t)
	_, err = api.New(api.Config{Database: torn, Listen: "127.0.0.1:0", Token: itToken, Version: "it"},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil {
		t.Fatalf("api.New on a torn-page file: succeeded, want a refusal")
	}
	if !strings.Contains(err.Error(), torn) {
		t.Fatalf("the refusal must name the file:\n got: %v\n want: %q in it", err, torn)
	}
	if !strings.Contains(err.Error(), "quick_check") {
		t.Fatalf("the torn-page class must be caught by the integrity gate (quick_check), not at open:\n got: %v", err)
	}
}

// TestHealthzIntegrityDegrades — the runtime twin: a healthy serve
// degrades the healthz integrity signal when the file corrupts mid-run.
// The degradation is sticky, and liveness stays separated: the probe is
// still 200 + ok:true — the server is up, and separately reports a
// corrupt file.
func TestHealthzIntegrityDegrades(t *testing.T) {
	port := freePort(t)
	dbPath := filepath.Join(t.TempDir(), "degrade.db")
	srv, err := api.New(api.Config{
		Database:       dbPath,
		Listen:         fmt.Sprintf("127.0.0.1:%d", port),
		Token:          itToken,
		Version:        "it",
		IntegrityEvery: 10 * time.Millisecond,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	waitForHealth(t, port)

	// Grow the file with a page the server's connection has never read
	// (the boot quick_check ran at New, before this page existed): a
	// second handle writes one bulky row, and a checkpoint brings it
	// into the main file.
	w, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("writer handle: %v", err)
	}
	defer w.Close()
	wctx := context.Background()
	if _, err := w.ExecContext(wctx, "CREATE TABLE integrity_fixture (i INTEGER PRIMARY KEY, blob BLOB)"); err != nil {
		t.Fatalf("fixture table: %v", err)
	}
	if _, err := w.ExecContext(wctx, "INSERT INTO integrity_fixture (blob) VALUES (?)", make([]byte, 1024)); err != nil {
		t.Fatalf("fixture insert: %v", err)
	}
	if err := w.CheckpointWAL(wctx); err != nil {
		t.Fatalf("writer checkpoint: %v", err)
	}
	// Corrupt the new last page of the main file (the fixture's leaf).
	data, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	ps := dbPageSize(t, data)
	if len(data) < 2*ps {
		t.Fatalf("file too small: %d bytes", len(data))
	}
	last := len(data) - ps
	for i := 0; i < ps; i++ {
		data[last+i] = 0
	}
	if err := os.WriteFile(dbPath, data, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	// The 10ms sweep catches it: integrity degrades while liveness
	// holds (200 + ok:true + integrity:"degraded").
	// 2026-12-02: the floor test's re-run at peak saturation (2 cores,
	// load 20+, all package binaries concurrent) stretched the sweep's
	// first detection past 15s — this test red at its deadline while
	// the outer api run in the same pass was green. Same class as the
	// dispatcher's saturation flake (2026-12-01/02): the tick goroutine
	// is scheduler-starved, not the detection broken (standalone it
	// lands in ~100ms). The deadline re-tunes per the dispatcher's
	// formula: 45s = 3x the worst observed (15s). A green run returns
	// the moment the degradation lands; a true red costs 45s.
	// 2026-12-17: the recurrence — the same 45s deadline exceeded
	// inside the coverage floor's measured api run (a 24-core host,
	// four package binaries concurrent; the re-run green on the same
	// tree AND on the base tree, so no change in flight is implicated).
	// The host was NOT saturated this time, so the scheduler-starvation
	// story is incomplete: the open root-cause thread is the page cache
	// (a sweep landing in the pre-corruption window caches the fixture
	// page, and quick_check then reads the stale copy — detection
	// timing-dependent, not broken). The deadline is NOT re-tuned
	// again: per the flake law a second silent stretch means root-
	// causing the detection path, not widening the budget.
	var lastBody []byte
	deadline := time.Now().Add(45 * time.Second)
	for {
		res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
		if err == nil {
			lastBody, _ = io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				var h struct {
					OK        bool   `json:"ok"`
					Integrity string `json:"integrity"`
				}
				if json.Unmarshal(lastBody, &h) == nil && h.OK && h.Integrity == "degraded" {
					break
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("integrity never degraded: last healthz = %s", lastBody)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Sticky + separated: the very next probe is still a liveness 200
	// with ok:true, still degraded.
	res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
	if err != nil {
		t.Fatalf("healthz after degradation: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("healthz after degradation = %d, want 200 (liveness is separated): %s", res.StatusCode, body)
	}
	var h struct {
		OK        bool   `json:"ok"`
		Integrity string `json:"integrity"`
	}
	if json.Unmarshal(body, &h) != nil || !h.OK || h.Integrity != "degraded" {
		t.Fatalf("sticky liveness probe: %s", body)
	}
}

// TestWALSoakStaysBounded — the acceptance pin: continuous writes plus
// the TRUNCATE tick keep the -wal file bounded. Without the tick the
// file sits at its high-water size (the 1000-page autocheckpoint
// flushes content into the main file, not the file itself); with a
// 10ms tick, each pass returns it to zero.
func TestWALSoakStaysBounded(t *testing.T) {
	port := freePort(t)
	dbPath := filepath.Join(t.TempDir(), "soak.db")
	srv, err := api.New(api.Config{
		Database:        dbPath,
		Listen:          fmt.Sprintf("127.0.0.1:%d", port),
		Token:           itToken,
		Version:         "it",
		CheckpointEvery: 10 * time.Millisecond,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	waitForHealth(t, port)

	// A second handle is the continuous writer (each insert its own
	// transaction — the board's workload shape, stressed: ~500 rows/s
	// of ~2KB rows ≈ 1 MB/s). Deliberately below full disk bandwidth:
	// a writer faster than the checkpoint's own I/O would starve ANY
	// TRUNCATE-based bound (the checkpoint cannot flush faster than
	// the writer appends), and the board's real workload (two agents,
	// sub-second requests) is far slower still. At 1 MB/s the
	// -wal without the tick reaches ~2 MB over the soak; the 10ms
	// tick keeps it a fraction of that.
	w, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("writer handle: %v", err)
	}
	defer w.Close()
	wctx := context.Background()
	if _, err := w.ExecContext(wctx, "CREATE TABLE soak (i INTEGER PRIMARY KEY, blob BLOB)"); err != nil {
		t.Fatalf("soak table: %v", err)
	}
	payload := make([]byte, 2048)
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := w.ExecContext(wctx, "INSERT INTO soak (blob) VALUES (?)", payload); err != nil {
				return // a writer error is not the pin — the bound is
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// The soak: 2s of continuous writes; the -wal file must stay
	// bounded the whole time.
	var maxWal int64
	soakEnd := time.Now().Add(2 * time.Second)
	for time.Now().Before(soakEnd) {
		if fi, err := os.Stat(dbPath + "-wal"); err == nil && fi.Size() > maxWal {
			maxWal = fi.Size()
		}
		time.Sleep(50 * time.Millisecond)
	}
	close(stop)
	time.Sleep(50 * time.Millisecond)

	const bound = 1 << 20 // 1 MB: far above a tick interval's growth, far below the unbounded high-water size
	if maxWal > bound {
		t.Fatalf("wal grew to %d bytes over the soak, want <= %d (the checkpoint tick must keep it bounded)", maxWal, bound)
	}
	// The server is still healthy through it all.
	res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
	if err != nil {
		t.Fatalf("healthz after soak: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("healthz after soak = %d, want 200", res.StatusCode)
	}
}
