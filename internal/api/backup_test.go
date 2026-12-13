// SPDX-License-Identifier: AGPL-3.0-only

// backup_test.go — the LIA-252 API pin: the owner-gated backup route
// serves a consistent snapshot of the live server's DB (the I5 parity
// law at the route level), the auth law (shared token in, personal
// token out, none out), and the scheduled snapshot job's retention
// (the newest K remain, nothing else).
package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// TestBackupRouteParity — the acceptance pin: a backup taken DURING
// writes restores to a standalone database that serves the same state
// (task rows identical, event log a gapless prefix of the source's),
// and a backup of the quiescent board is byte-identical to the live
// board's export (the I5 law, TestBackupParity, at the route level).
func TestBackupRouteParity(t *testing.T) {
	clock := fixedClock{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	tmp := t.TempDir()
	dbA := filepath.Join(tmp, "parity-a.db")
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
	defer tsA.Close()

	st, data := rest(t, tsA.URL, "POST", "/api/v1/boards", itAgent,
		jsonBody(t, map[string]any{"name": "BackupParity"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	var t2 model.Task
	st, data = rest(t, tsA.URL, "POST", "/api/v1/boards/"+board.Key+"/tasks", itAgent,
		jsonBody(t, map[string]any{"title": "T1"}))
	if st != http.StatusCreated {
		t.Fatalf("create T1: %d %s", st, data)
	}
	st, data = rest(t, tsA.URL, "POST", "/api/v1/boards/"+board.Key+"/tasks", itAgent,
		jsonBody(t, map[string]any{"title": "T2"}))
	if st != http.StatusCreated || json.Unmarshal(data, &t2) != nil {
		t.Fatalf("create T2: %d %s", st, data)
	}

	// --- the writer: durable comment traffic during the backup ---------
	// A plain HTTP call, not rest(): the goroutine must not touch the
	// test (t.Fatalf from a non-test goroutine is unsafe).
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			req, err := http.NewRequest("POST",
				tsA.URL+"/api/v1/boards/"+board.Key+"/tasks/"+t2.Key+"/comments",
				bytes.NewReader([]byte(`{"body":"tick"}`)))
			if err != nil {
				return
			}
			req.Header.Set("Authorization", "Bearer "+itToken)
			req.Header.Set("X-Agent", itAgent)
			req.Header.Set("Content-Type", "application/json")
			r2, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			io.Copy(io.Discard, r2.Body)
			r2.Body.Close()
			if r2.StatusCode != http.StatusCreated && r2.StatusCode != http.StatusOK {
				return
			}
		}
	}()

	// --- the online backup: headers + a standalone-restorable file -----
	// Tokenless first: the route is the owner's — refused before any
	// snapshot is written.
	res, err := http.Get(tsA.URL + "/api/v1/backup")
	if err != nil {
		t.Fatalf("tokenless backup GET: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tokenless backup = %d, want 401 (the route is the owner's)", res.StatusCode)
	}
	// With the shared token (the owner): the snapshot streams.
	getBackup := func() []byte {
		t.Helper()
		req, err := http.NewRequest("GET", tsA.URL+"/api/v1/backup", nil)
		if err != nil {
			t.Fatalf("backup request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+itToken)
		r2, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("backup GET (token): %v", err)
		}
		defer r2.Body.Close()
		if r2.StatusCode != http.StatusOK {
			t.Fatalf("backup (token) = %d", r2.StatusCode)
		}
		b, err := io.ReadAll(r2.Body)
		if err != nil {
			t.Fatalf("read backup: %v", err)
		}
		return b
	}
	snap := getBackup()
	// The snapshot's own headers (the tokenless res above carries the
	// 401 headers, not the snapshot's).
	req, _ := http.NewRequest("GET", tsA.URL+"/api/v1/backup", nil)
	req.Header.Set("Authorization", "Bearer "+itToken)
	hres, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("backup GET (headers): %v", err)
	}
	hres.Body.Close()
	if ct := hres.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("Content-Type = %q, want application/octet-stream", ct)
	}
	wantName := store.SnapshotName(clock.now.UTC().Format("20060102T150405Z"))
	if cd := hres.Header.Get("Content-Disposition"); !strings.Contains(cd, wantName) {
		t.Fatalf("Content-Disposition = %q, want the filename %s", cd, wantName)
	}
	if !bytes.HasPrefix(snap, []byte("SQLite format 3\x00")) {
		t.Fatalf("backup is not a SQLite file (first bytes %q)", snap[:min(16, len(snap))])
	}
	close(stop)
	wg.Wait()

	// Restore = open the file standalone. It must serve the same board
	// state: identical task rows, and its event log is a gapless prefix
	// of the source's (the writer may have appended after the instant).
	srcDB, err := store.Open(dbA)
	if err != nil {
		t.Fatalf("open src: %v", err)
	}
	defer srcDB.Close()
	snapFile := filepath.Join(tmp, "online-snapshot.db")
	if err := os.WriteFile(snapFile, snap, 0o644); err != nil {
		t.Fatal(err)
	}
	snapDB, err := store.Open(snapFile)
	if err != nil {
		t.Fatalf("open snapshot (it must be standalone): %v", err)
	}
	defer snapDB.Close()
	ctx := context.Background()
	srcTasks, err := store.AllTasks(ctx, srcDB, board.Key)
	if err != nil {
		t.Fatalf("src tasks: %v", err)
	}
	snapTasks, err := store.AllTasks(ctx, snapDB, board.Key)
	if err != nil {
		t.Fatalf("snapshot tasks: %v", err)
	}
	if len(snapTasks) != len(srcTasks) {
		t.Fatalf("snapshot tasks = %d rows, want %d", len(snapTasks), len(srcTasks))
	}
	for i := range srcTasks {
		if snapTasks[i].Key != srcTasks[i].Key || snapTasks[i].Status != srcTasks[i].Status ||
			snapTasks[i].Assignee != srcTasks[i].Assignee {
			t.Fatalf("task[%d] = (%s,%s,%s), want (%s,%s,%s)", i,
				snapTasks[i].Key, snapTasks[i].Status, snapTasks[i].Assignee,
				srcTasks[i].Key, srcTasks[i].Status, srcTasks[i].Assignee)
		}
	}
	const big = 100000
	srcEvs, err := store.ListEvents(ctx, srcDB, board.Key, 0, big)
	if err != nil {
		t.Fatalf("src events: %v", err)
	}
	snapEvs, err := store.ListEvents(ctx, snapDB, board.Key, 0, big)
	if err != nil {
		t.Fatalf("snapshot events: %v", err)
	}
	if len(snapEvs) > len(srcEvs) || len(snapEvs) == 0 {
		t.Fatalf("snapshot log = %d events vs source %d (want a non-empty prefix)", len(snapEvs), len(srcEvs))
	}
	bySeq := make(map[int64]*store.Event, len(srcEvs))
	for _, e := range srcEvs {
		bySeq[e.Seq] = e
	}
	for i, e := range snapEvs {
		want, ok := bySeq[e.Seq]
		if !ok {
			t.Fatalf("restored event seq %d not in the source log", e.Seq)
		}
		if want.Kind != e.Kind || want.Actor != e.Actor {
			t.Fatalf("restored event seq %d = (%s,%s), want (%s,%s)", e.Seq, e.Kind, e.Actor, want.Kind, want.Actor)
		}
		if e.Seq != int64(i+1) {
			t.Fatalf("restored log gap at index %d: seq %d", i, e.Seq)
		}
	}

	// --- the two new rows' events (board + task creation) are all
	// there, gapless — the loop above pins the shape.

	// --- the quiescent parity: the I5 law at the route level --------------
	// No writer now: a fresh snapshot and the live export read the same
	// state, so with the shared fixed clock the exports must be
	// byte-identical (the same law TestBackupParity pins for the
	// stop-copy path).
	snap2 := getBackup()
	goldenSt, golden := rest(t, tsA.URL, "GET", "/api/v1/export?board="+board.Key, itAgent, nil)
	if goldenSt != http.StatusOK {
		t.Fatalf("golden export: %d %s", goldenSt, golden)
	}
	snap2File := filepath.Join(tmp, "quiescent-snapshot.db")
	if err := os.WriteFile(snap2File, snap2, 0o644); err != nil {
		t.Fatal(err)
	}
	srvB, err := api.New(api.Config{
		Database: snap2File,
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
	restSt, restored := rest(t, tsB.URL, "GET", "/api/v1/export?board="+board.Key, itAgent, nil)
	if restSt != http.StatusOK {
		t.Fatalf("restored export: %d %s", restSt, restored)
	}
	if !bytes.Equal(golden, restored) {
		t.Fatalf("route backup parity broken:\ngolden:   %s\nrestored: %s", golden, restored)
	}
}

// TestBackupRouteAuth — the auth law: the route is the owner's. No
// token = 401; a personal (agent) token = 403 (the admin surface is
// the shared token's; the board's whole database is not work data);
// the shared token = 200.
func TestBackupRouteAuth(t *testing.T) {
	e := newStrictItEnv(t)

	// No token.
	st, body := e.do(t, "GET", "/api/v1/backup", map[string]string{}, nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("tokenless backup = %d, want 401: %s", st, body)
	}

	// Personal (agent) token: identity locked to its owner, and the
	// admin surface is refused to locked tokens (requireSharedToken).
	personal := issueToken(t, e, "bk-agent")
	st, body = e.do(t, "GET", "/api/v1/backup",
		map[string]string{"Authorization": "Bearer " + personal}, nil)
	if st != http.StatusForbidden {
		t.Fatalf("personal token on backup = %d, want 403: %s", st, body)
	}

	// Shared token (the owner): the snapshot streams.
	st, body = e.do(t, "GET", "/api/v1/backup", itHeaders("bk-observer"), nil)
	if st != http.StatusOK {
		t.Fatalf("shared token on backup = %d, want 200: %s", st, body)
	}
	if !bytes.HasPrefix(body, []byte("SQLite format 3\x00")) {
		t.Fatalf("backup body is not a SQLite file (first bytes %q)", body[:min(16, len(body))])
	}
}

// TestBackupJobBackupError — the job's failure law: a pass whose
// VACUUM INTO fails (the destination already exists — the store-level
// refusal) logs, removes the failed file, and keeps serving. The test
// also pins the BackupEvery default: with it unset, the period is 24h,
// so exactly ONE pass runs (at start) — the test is deterministic
// because of that.
func TestBackupJobBackupError(t *testing.T) {
	tmp := t.TempDir()
	backupDir := filepath.Join(tmp, "snapshots")
	clock := fixedClock{now: time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)}
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-plant the exact destination the fixed-clock pass computes:
	// VACUUM INTO refuses to overwrite it, so the pass fails and must
	// remove the file (the failed-pass cleanup).
	dst := filepath.Join(backupDir, store.SnapshotName(clock.now.UTC().Format("20060102T150405Z")))
	if err := os.WriteFile(dst, []byte("pre-planted"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv, err := api.New(api.Config{
		Database:    filepath.Join(tmp, "job.db"),
		Listen:      "127.0.0.1:0",
		Token:       itToken,
		Version:     "it",
		BackupDir:   backupDir,
		BackupEvery: 0, // = the 24h default: one pass (at start), then quiet
		BackupKeep:  7,
		Clock:       clock,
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
	defer func() {
		cancel()
		<-done
	}()

	// The single start pass must have run and removed the failed file.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(dst); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the failed pass never removed the pre-planted destination")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Nothing else may be in the directory: no partial snapshot.
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatalf("read backup dir: %v", err)
	}
	for _, en := range entries {
		if strings.HasSuffix(en.Name(), "-journal") ||
			strings.HasSuffix(en.Name(), "-wal") ||
			strings.HasSuffix(en.Name(), "-shm") {
			continue
		}
		t.Fatalf("unexpected file after the failed pass: %s", en.Name())
	}
}

// TestBackupJobMkdirError — a pass whose snapshot directory cannot be
// created (the parent path is a file) logs and skips: no partial state,
// the server keeps running, and the directory never appears.
func TestBackupJobMkdirError(t *testing.T) {
	tmp := t.TempDir()
	blocker := filepath.Join(tmp, "blocker")
	if err := os.WriteFile(blocker, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	backupDir := filepath.Join(blocker, "snapshots") // impossible: parent is a file
	srv, err := api.New(api.Config{
		Database:    filepath.Join(tmp, "job.db"),
		Listen:      "127.0.0.1:0",
		Token:       itToken,
		Version:     "it",
		BackupDir:   backupDir,
		BackupEvery: 10 * time.Millisecond,
		BackupKeep:  2,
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
	defer func() {
		cancel()
		<-done
	}()
	// Several passes (10ms ticker) must have run: the directory must
	// still be unusable. os.Stat on the impossible path errors (ENOTDIR,
	// not ENOENT — the parent is a file): ANY error means the job never
	// got a directory, and its error branch executed either way.
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(backupDir); err == nil {
		t.Fatalf("the impossible backup dir exists (the mkdir failure was not skipped)")
	}
}

// steppedClock advances one step per Now() call: the snapshot job's
// passes each get a distinct UTC second, so the snapshot names differ
// and the retention prune actually has something to prune.
type steppedClock struct {
	mu   sync.Mutex
	now  time.Time
	step time.Duration
}

func (c *steppedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.now
	c.now = c.now.Add(c.step)
	return out
}

// TestBackupJobRetention — the scheduled snapshot job (the serve
// flags' server side): with a short period and keep 2, exactly the
// newest two snapshots remain — and they are from distinct passes at
// least two steps apart, so the older ones were pruned, not merely
// never created.
func TestBackupJobRetention(t *testing.T) {
	tmp := t.TempDir()
	backupDir := filepath.Join(tmp, "snapshots")
	clock := &steppedClock{now: time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC), step: time.Second}
	srv, err := api.New(api.Config{
		Database:    filepath.Join(tmp, "job.db"),
		Listen:      "127.0.0.1:0",
		Token:       itToken,
		Version:     "it",
		BackupDir:   backupDir,
		BackupEvery: 10 * time.Millisecond,
		BackupKeep:  2,
		Clock:       clock,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Run(ctx) // Run owns the job goroutines; cancel ends it
	}()
	defer func() {
		cancel()
		<-done
	}()

	nameRe := regexp.MustCompile(`^liaisely-\d{8}T\d{6}Z\.db$`)
	firstSeen := ""
	deadline := time.Now().Add(15 * time.Second)
	var names []string
	for {
		if entries, err := os.ReadDir(backupDir); err == nil {
			names = nil
			newest := ""
			for _, en := range entries {
				// A VACUUM INTO mid-pass writes the snapshot through
				// SQLite's normal machinery: transient -journal/-wal/-shm
				// sidecars can be seen between the write and its
				// checkpoint. They are not snapshots — skip them.
				if strings.HasSuffix(en.Name(), "-journal") ||
					strings.HasSuffix(en.Name(), "-wal") ||
					strings.HasSuffix(en.Name(), "-shm") {
					continue
				}
				if !nameRe.MatchString(en.Name()) {
					t.Fatalf("unexpected file in the backup dir: %s", en.Name())
				}
				names = append(names, en.Name())
				if en.Name() > newest {
					newest = en.Name()
				}
			}
			if firstSeen == "" && len(names) > 0 {
				firstSeen = oldestOf(names)
			}
			// Steady state: exactly two files, and the newest at least
			// two whole steps ahead of the first ever seen (three or
			// more distinct snapshots existed; the older were removed).
			if len(names) == 2 && firstSeen != "" && stampAhead(newest, firstSeen) >= 2 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("job never reached the retention steady state (last: %v)", names)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// oldestOf is the lexicographic minimum (the snapshot names are
// chronologically sortable — that is the law they are named for).
func oldestOf(names []string) string {
	if len(names) == 0 {
		return ""
	}
	out := names[0]
	for _, n := range names[1:] {
		if n < out {
			out = n
		}
	}
	return out
}

// stampAhead is how many whole seconds the newer snapshot's UTC stamp is
// ahead of the older's (the names carry the stamp: lexicographic order
// is chronological order).
func stampAhead(newer, older string) int {
	f := func(n string) time.Time {
		ts, err := time.Parse("20060102T150405Z", strings.TrimSuffix(strings.TrimPrefix(n, "liaisely-"), ".db"))
		if err != nil {
			return time.Time{}
		}
		return ts
	}
	d := f(newer).Sub(f(older))
	return int(d / time.Second)
}
