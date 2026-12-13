// SPDX-License-Identifier: AGPL-3.0-only

// integrity_test.go — the LIA-255 pins at the store level: quick_check
// on a healthy file, on a zero-byte file (the first-run serve path), on
// a garbage file (refused at open), and on a torn page (the header is
// intact — only quick_check catches it); and the TRUNCATE checkpoint
// that bounds the -wal file.
package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// craftTornPageDB builds a healthy board DB with one 1KB row in a raw
// fixture table, closes it (the last connection checkpoints the WAL
// into the main file and removes it), then zeros the file's LAST page.
// The header page is untouched: Open and Migrate pass, so only
// quick_check can catch this — the failure class the task pins (valid
// header, torn page: "random engine errors days later" instead of a
// clean refusal).
func craftTornPageDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "torn.db")
	db, err := Open(path)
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
	ps := pageSize(t, data)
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

// pageSize reads the database page size from the header (bytes 16-17,
// big-endian; the value 1 means 65536).
func pageSize(t *testing.T, data []byte) int {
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

// TestIntegrityCheckHealthy — a fresh (migrated) file passes the gate.
func TestIntegrityCheckHealthy(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "healthy.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if err := db.IntegrityCheck(context.Background()); err != nil {
		t.Fatalf("quick_check on a healthy file: %v", err)
	}
}

// TestIntegrityCheckZeroByteFile — the first-run serve path: a zero-byte
// file is a valid empty database (the SQLite format law) and passes.
// Open migrates it, and the gate runs on the initialized file.
func TestIntegrityCheckZeroByteFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.db")
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open a zero-byte file: %v", err)
	}
	defer db.Close()
	if err := db.IntegrityCheck(context.Background()); err != nil {
		t.Fatalf("quick_check on the fresh (zero-byte-origin) file: %v", err)
	}
}

// TestOpenGarbageFileRefused — a file that is not a database at all
// (the torn-write / empty-volume class): Open itself refuses (the
// driver rejects the header), so the boot gate's first line never
// passes.
func TestOpenGarbageFileRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "garbage.db")
	if err := os.WriteFile(path, []byte("this is definitely not a sqlite database"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("open on a garbage file: succeeded, want a refusal")
	}
}

// TestIntegrityCheckTornPage — the deeper class: the header is intact
// (Open and Migrate pass), the torn page is caught by quick_check, and
// the error names the file (the exact line the operator reads).
func TestIntegrityCheckTornPage(t *testing.T) {
	path := craftTornPageDB(t)
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open on a torn-page file must succeed (the header is intact): %v", err)
	}
	defer db.Close()
	err = db.IntegrityCheck(context.Background())
	if err == nil {
		t.Fatal("quick_check on a torn page: ok, want an error")
	}
	if !strings.Contains(err.Error(), path) {
		t.Fatalf("the error must name the file:\n got: %v\n want: %q in it", err, path)
	}
}

// TestCheckpointWALBoundsFile — continuous writes grow the WAL; the
// TRUNCATE checkpoint returns the file to (at most) one page.
func TestCheckpointWALBoundsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wal.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, "CREATE TABLE integrity_fixture (i INTEGER PRIMARY KEY, blob BLOB)"); err != nil {
		t.Fatalf("create: %v", err)
	}
	for i := 0; i < 300; i++ {
		if _, err := db.ExecContext(ctx, "INSERT INTO integrity_fixture (blob) VALUES (?)", make([]byte, 1024)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	wal := path + "-wal"
	if _, err := os.Stat(wal); err != nil {
		t.Fatalf("wal missing after writes: %v", err)
	}
	if err := db.CheckpointWAL(ctx); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	fi, err := os.Stat(wal)
	if err != nil {
		t.Fatalf("wal gone after checkpoint: %v", err)
	}
	const bound = 4096 // one page of slack at most
	if fi.Size() > bound {
		t.Fatalf("wal after TRUNCATE = %d bytes, want <= %d", fi.Size(), bound)
	}
}

// TestCheckpointWALBusyIsBounded — the hang the design must not ship:
// a concurrent connection holding a write transaction (BEGIN IMMEDIATE
// via the _txlock=immediate DSN) makes the TRUNCATE checkpoint wait,
// and it does NOT return the busy flag on its own — it hangs. The
// serve's WAL tick therefore runs under a per-tick deadline (the api
// job), and this pins that the deadline releases it: the call comes
// back with an error, and the connection is usable again (a checkpoint
// that could never finish would otherwise freeze every request behind
// the serve's single-connection pool).
func TestCheckpointWALBusyIsBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.db")
	db1, err := Open(path)
	if err != nil {
		t.Fatalf("open db1: %v", err)
	}
	defer db1.Close()
	ctx := context.Background()
	if _, err := db1.ExecContext(ctx, "CREATE TABLE integrity_fixture (i INTEGER PRIMARY KEY, blob BLOB)"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db1.ExecContext(ctx, "INSERT INTO integrity_fixture (blob) VALUES (?)", make([]byte, 1024)); err != nil {
		t.Fatalf("insert: %v", err)
	}
	// A second connection holds a write transaction for the whole test
	// (BEGIN IMMEDIATE = the DSN's write lock, plus a read snapshot).
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("open db2: %v", err)
	}
	defer db2.Close()
	tx, err := db2.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin db2: %v", err)
	}
	defer tx.Rollback()
	// The read goes through the transaction (its own connection): db2's
	// pool is single-connection and that connection is the
	// transaction's — a pool-side query would wait for a connection
	// that never frees.
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM integrity_fixture").Scan(&n); err != nil {
		t.Fatalf("read on db2: %v", err)
	}
	// The bounded deadline (2s, the api job's 30s in miniature) must
	// release the checkpoint — this test hangs (not fails fast) if it
	// does not.
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	start := time.Now()
	if err := db1.CheckpointWAL(cctx); err == nil {
		t.Fatal("checkpoint with a held write transaction: succeeded, want the bounded error")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the bounded checkpoint took %v, want ~2s (the deadline must release it)", d)
	}
	// The connection is usable again: the deadline released it, it did
	// not wedge the pool.
	if err := db1.PingContext(ctx); err != nil {
		t.Fatalf("db1 wedged after the bounded checkpoint: %v", err)
	}
}
