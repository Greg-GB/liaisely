// SPDX-License-Identifier: AGPL-3.0-only

// Package retention implements log retention + archive compaction (plan
// M7 §4.5, D4): bound the hot DB over months/years while the audit log
// stays reconstructable (invariant §2.4).
//
// Compaction is a MOVE, never a drop: candidate rows are written to an
// immutable gzipped JSONL archive next to the DB, with a sidecar manifest
// (row count, per-board seq ranges, sha256 of the gzipped bytes). The hot
// delete runs ONLY after the archive verifies from disk; a failed verify
// deletes the just-written archive and leaves the hot rows intact.
//
// Eligibility (plan §4.5): an event is a candidate only when (a) older
// than the retention window and (b) it belongs to a CLOSED task (end role,
// no live claim). Events of active tasks are never candidates, and so are
// board-level events (task_id NULL) — they are few, and stay hot in M7
// (documented). Events of a task whose row was deleted are not candidates
// either (the selection join to tasks fails) — conservative by design:
// rather than lose the joinability of an old event, it stays hot.
//
// There is no hidden clock: Compact takes `now` from its caller (CLI: the
// wall clock; server: the injected logic.Clock), which is also what makes
// the window arithmetic testable with a fake clock.
package retention

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// Manifest is the archive sidecar (<archive>.meta.json): enough to verify
// the archive without the hot DB. SHA256 is the hex digest of the GZIPPED
// archive bytes (not the payload) — the file as stored is the unit of
// backup parity, so the file is what the hash pins.
type Manifest struct {
	CreatedAt string              `json:"created_at"` // RFC3339Nano UTC
	SourceDB  string              `json:"source_db"`  // db file name, e.g. "liaisely.db"
	Rows      int                 `json:"rows"`
	PerBoard  map[string][2]int64 `json:"per_board"` // board -> [seq_min, seq_max]
	SHA256    string              `json:"sha256"`
	// PrunedAt is set when the payload was deleted on policy (Prune, plan
	// M8 D4): the manifest is the record that justifies the missing
	// payload to Verify. Empty = the payload must be present.
	PrunedAt string `json:"pruned_at,omitempty"`
}

// Archive is one on-disk archive: the gzipped JSONL plus its manifest.
type Archive struct {
	Path     string
	MetaPath string
	Manifest Manifest
}

// Report is the outcome of one Compact pass (also the CLI's output).
type Report struct {
	Candidates int            `json:"candidates"`
	Archived   int            `json:"archived"`
	Archives   []string       `json:"archives,omitempty"` // files written this pass
	PerBoard   map[string]int `json:"per_board,omitempty"`
}

// VerifyReport is the evidence a passed Verify produces (the `replay`
// output): the global seq high-water mark and where the rows live.
type VerifyReport struct {
	Max      int64          `json:"max"`                 // global seq high-water mark (0 = no events at all)
	Hot      int            `json:"hot"`                 // hot rows in 1..max
	Archived int            `json:"archived"`            // archived rows in 1..max
	Archives int            `json:"archives"`            // archive files verified
	Pruned   int            `json:"pruned,omitempty"`    // rows in pruned manifests (payload deleted on policy; range-justified, not row-recounted)
	PerBoard map[string]int `json:"per_board,omitempty"` // board -> rows (hot + archived; pruned rows are range-only and cannot be attributed per board)
}

// archiveEvent is the canonical JSONL row of an archive: the hot row plus
// the resolved task key, and data as a JSON object (not an escaped
// string), so the archive is readable standalone.
type archiveEvent struct {
	Seq     int64     `json:"seq"`
	Board   string    `json:"board"`
	TaskID  *int64    `json:"task_id"`
	TaskKey *string   `json:"task_key,omitempty"`
	Kind    string    `json:"kind"`
	Actor   string    `json:"actor"`
	Data    any       `json:"data"`
	At      time.Time `json:"at"`
}

// ArchiveBaseName is the archive file prefix: the db file name (including
// its .db) plus ".archive-", so archives are findable next to their DB.
func ArchiveBaseName(db *store.DB) string {
	return filepath.Base(db.Path) + ".archive-"
}

// ListArchives returns the DB's archives sorted by file name. An archive
// is either a "<base>.archive-*.jsonl.gz" payload with its manifest, or a
// manifest standing alone: a PRUNED archive (plan M8 D4) whose payload was
// verified against this manifest and deleted on policy. A PAYLOAD without
// a manifest is an ERROR, not skipped: a crash between the archive write
// and the meta write can leave one behind, and an audit log that silently
// ignores a half-archive is an audit log that hides its own corruption
// (the operator removes the orphan file once they have inspected it).
func ListArchives(db *store.DB) ([]Archive, error) {
	dir := filepath.Dir(db.Path)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read archive dir %s: %w", dir, err)
	}
	base := ArchiveBaseName(db)
	seen := map[string]bool{}
	var out []Archive
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		switch {
		case strings.HasPrefix(name, base) && strings.HasSuffix(name, ".jsonl.gz"):
			path := filepath.Join(dir, name)
			m, err := readMeta(path + ".meta.json")
			if err != nil {
				return nil, fmt.Errorf("archive %s: %w", name, err)
			}
			out = append(out, Archive{Path: path, MetaPath: path + ".meta.json", Manifest: m})
			seen[name] = true
		case strings.HasPrefix(name, base) && strings.HasSuffix(name, ".meta.json"):
			payload := strings.TrimSuffix(name, ".meta.json")
			if seen[payload] {
				continue // the pair was already listed from its payload
			}
			path := filepath.Join(dir, payload)
			m, err := readMeta(filepath.Join(dir, name))
			if err != nil {
				return nil, fmt.Errorf("archive %s: %w", payload, err)
			}
			out = append(out, Archive{Path: path, MetaPath: path + ".meta.json", Manifest: m})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func readMeta(path string) (Manifest, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, fmt.Errorf("read manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return Manifest{}, fmt.Errorf("parse manifest: %w", err)
	}
	return m, nil
}

// Compact archives one pass (plan M7 §4.5). For each board (or the one
// named), events older than `retention` on tasks in an end role with no
// live claim move to an immutable archive file next to the DB; the hot
// delete runs only after the archive verifies from disk.
//
//   - the per-board window (M13, LIA-338): a board's own value (set at
//     create, seconds) wins when > 0; otherwise the fallback (the
//     caller's window — the server's --retention flag) applies. 0 =
//     inherit, byte-for-byte the pre-LIA-338 behaviour. A board with no
//     effective window (both <= 0) is untouched — the zero-behaviour
//     gate, now per board.
//   - board == "": every board; else just that one (refused if absent).
//   - now is supplied by the caller — see the package comment.
//
// Idempotent: a second pass finds no candidates and writes nothing.
func Compact(ctx context.Context, db *store.DB, now time.Time, board string, fallback time.Duration) (*Report, error) {
	boards, err := boardsFor(ctx, db, board)
	if err != nil {
		return nil, err
	}
	rep := &Report{}
	var cands []store.RetentionCandidate
	for _, b := range boards {
		// The effective window for this board (M13, LIA-338): the
		// board's own value when set, the fallback otherwise.
		w := time.Duration(b.Retention) * time.Second
		if w <= 0 {
			w = fallback
		}
		if w <= 0 {
			continue
		}
		cutoff := now.Add(-w)
		end, err := endStatuses(b.WorkflowJSON)
		if err != nil {
			// Board context on the error (G5, LIA-263): the job's log
			// line carries the error, so every per-board failure names
			// its board.
			return nil, fmt.Errorf("board %s: %w", b.Key, err)
		}
		cs, err := store.SelectRetentionCandidates(ctx, db, b.Key, end, cutoff)
		if err != nil {
			return nil, fmt.Errorf("board %s: %w", b.Key, err)
		}
		if len(cs) > 0 {
			if rep.PerBoard == nil {
				rep.PerBoard = map[string]int{}
			}
			rep.PerBoard[b.Key] = len(cs)
		}
		cands = append(cands, cs...)
	}
	if len(cands) == 0 {
		return rep, nil
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].Seq < cands[j].Seq })
	rep.Candidates = len(cands)

	path, m, err := writeArchive(db, now, cands)
	if err != nil {
		return nil, err
	}
	// The verify-before-delete gate: the archive is re-read FROM DISK and
	// proven to carry exactly the candidate set. A failure deletes the
	// just-written archive files and leaves the hot rows intact.
	if err := verifyArchiveFromDisk(path, m, cands); err != nil {
		os.Remove(path)
		os.Remove(path + ".meta.json")
		return nil, fmt.Errorf("archive %s failed verify (hot rows intact): %w", filepath.Base(path), err)
	}
	seqs := make([]int64, len(cands))
	for i, c := range cands {
		seqs[i] = c.Seq
	}
	n, err := store.DeleteEventsBySeq(ctx, db, seqs)
	if err != nil {
		return nil, fmt.Errorf("hot delete: %w", err)
	}
	if n != len(seqs) {
		return nil, fmt.Errorf("hot delete removed %d of %d rows (the archive is intact; inspect the hot table)", n, len(seqs))
	}
	rep.Archived = n
	rep.Archives = []string{path}

	// The compaction audit marker (M7 §4.5, LIA-260): the log records its
	// own compaction. Written only after verify-before-delete and the hot
	// delete both succeeded — a failed pass archives nothing and writes
	// nothing. The event is a GLOBAL audit row (board "", the store.Audit
	// pattern): a pass may span boards, and compaction is a database
	// operation, not a board act.
	if n > 0 {
		data := compactEventData{
			Rows:   n,
			SeqMin: cands[0].Seq,
			SeqMax: cands[len(cands)-1].Seq,
			Boards: rep.PerBoard,
			Archives: []compactArchive{
				{File: filepath.Base(path), SHA256: m.SHA256},
			},
		}
		b, err := json.Marshal(data)
		if err != nil {
			return nil, fmt.Errorf("marshal retention-compact event: %w", err)
		}
		if err := store.WriteTx(ctx, db, func(tx *sql.Tx) error {
			_, err := store.AppendAuditTx(ctx, tx, string(model.EventRetentionCompact), model.RetentionActor, string(b), now)
			return err
		}); err != nil {
			// The rows are already archived and deleted; a missing marker
			// is an audit gap, so fail the pass loudly (the server's
			// retention error line) instead of returning a clean report.
			return nil, fmt.Errorf("retention-compact event (rows already archived; inspect the log): %w", err)
		}
	}

	return rep, nil
}

// compactEventData is the payload of a retention-compact event: what
// moved, the global seq range that was archived, and the digests that
// pin the archives.
type compactEventData struct {
	Rows     int              `json:"rows"`
	SeqMin   int64            `json:"seq_min"`
	SeqMax   int64            `json:"seq_max"`
	Boards   map[string]int   `json:"boards,omitempty"`
	Archives []compactArchive `json:"archives"`
}

// compactArchive names one archive written by the pass and the digest
// that pins its gzipped bytes (the same sha256 the manifest carries).
type compactArchive struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
}

// Verify is the archive-aware gapless replay check: the M5/M6 "1..max"
// gate extended across the hot/archive boundary. Every seq 1..max must exist
// EXACTLY ONCE — in the hot table or in one non-pruned archive — and
// every non-pruned archive's manifest must verify from disk (sha256, row
// count, per-board seq ranges, no duplicate seqs).
//
// Prune-aware (plan M8 D4): a manifest marked pruned_at with its payload
// deleted on policy is accepted — its per-board seq ranges are the only
// record left of what the payload held (the exact set is unknowable
// without it), so coverage inside a pruned range is range-based. A
// missing payload on an UNMARKED manifest is never a policy hole: it
// fails the check. After the payload is gone the pruned manifest is
// trusted as-is — the protection is the verify-before-delete gate in
// Prune itself, which never deletes an unverified payload.
//
// Gaplessness is a property of the GLOBAL log: events.seq is a global PK
// and boards interleave, so no per-board 1..max exists. When board is
// non-empty it scopes only the per-board report line; the coverage check
// is always global.
func Verify(ctx context.Context, db *store.DB, board string) (*VerifyReport, error) {
	archives, err := ListArchives(db)
	if err != nil {
		return nil, err
	}
	hot, err := store.HotSeqs(ctx, db, "")
	if err != nil {
		return nil, err
	}
	counts := make(map[int64]int, len(hot))
	for _, s := range hot {
		counts[s]++
	}
	archivedRows := 0
	archivedPerBoard := map[string]int{}
	prunedRows := 0
	prunedRanges := map[string][2]int64{} // board -> [min,max] over pruned manifests
	for _, a := range archives {
		if !fileExists(a.Path) {
			if a.Manifest.PrunedAt == "" {
				return nil, fmt.Errorf("archive %s: payload missing and the manifest is unmarked — the rows are lost without a policy decision (restore the file, or inspect the manifest before marking it pruned)", filepath.Base(a.Path))
			}
			// Pruned (plan M8 D4): the payload was verified against this
			// manifest and deleted on policy. Its per-board ranges are
			// what justify the hole (see the coverage note above).
			prunedRows += a.Manifest.Rows
			for b, r := range a.Manifest.PerBoard {
				if cur, ok := prunedRanges[b]; !ok {
					prunedRanges[b] = r
				} else {
					if r[0] < cur[0] {
						cur[0] = r[0]
					}
					if r[1] > cur[1] {
						cur[1] = r[1]
					}
					prunedRanges[b] = cur
				}
			}
			continue
		}
		rows, sum, err := readArchive(a.Path)
		// The pinned hash first: a corrupt file fails its sha256 check,
		// which is the contract the manifest promises (and covers decode
		// failures that also change the bytes).
		if hex.EncodeToString(sum[:]) != a.Manifest.SHA256 {
			return nil, fmt.Errorf("archive %s: sha256 = %x, manifest says %s", filepath.Base(a.Path), sum, a.Manifest.SHA256)
		}
		if err != nil {
			return nil, fmt.Errorf("archive %s: %w", filepath.Base(a.Path), err)
		}
		if len(rows) != a.Manifest.Rows {
			return nil, fmt.Errorf("archive %s: rows = %d, manifest says %d", filepath.Base(a.Path), len(rows), a.Manifest.Rows)
		}
		perBoard := map[string][2]int64{}
		seen := make(map[int64]bool, len(rows))
		for i, ae := range rows {
			if seen[ae.Seq] {
				return nil, fmt.Errorf("archive %s: duplicate seq %d (row %d)", filepath.Base(a.Path), ae.Seq, i)
			}
			seen[ae.Seq] = true
			r, ok := perBoard[ae.Board]
			if !ok {
				r = [2]int64{ae.Seq, ae.Seq}
			} else {
				if ae.Seq < r[0] {
					r[0] = ae.Seq
				}
				if ae.Seq > r[1] {
					r[1] = ae.Seq
				}
			}
			perBoard[ae.Board] = r
			archivedPerBoard[ae.Board]++
		}
		if len(perBoard) != len(a.Manifest.PerBoard) {
			return nil, fmt.Errorf("archive %s: per-board boards = %d, manifest says %d", filepath.Base(a.Path), len(perBoard), len(a.Manifest.PerBoard))
		}
		for b, r := range perBoard {
			if mr, ok := a.Manifest.PerBoard[b]; !ok || mr != r {
				return nil, fmt.Errorf("archive %s: per-board range for %q = %v, manifest says %v", filepath.Base(a.Path), b, r, a.Manifest.PerBoard[b])
			}
		}
		archivedRows += len(rows)
		for _, ae := range rows {
			counts[ae.Seq]++
		}
	}
	max := int64(0)
	for s := range counts {
		if s > max {
			max = s
		}
	}
	// A seq is policy-justified when it falls inside a pruned manifest's
	// per-board range (range-based — the exact set is gone with the
	// payload). Everything else must exist exactly once.
	covered := func(s int64) bool {
		for _, r := range prunedRanges {
			if s >= r[0] && s <= r[1] {
				return true
			}
		}
		return false
	}
	// The tail check: the seq high-water counter (schema v4) remembers the
	// highest seq ever allocated. A deleted NEWEST event leaves the 1..max
	// union untouched (max is derived from what exists), so without this
	// check a lost tail is invisible — the counter is what makes it fail.
	// A tail inside a pruned range is a policy hole, not a loss.
	hw, err := store.SeqHighWater(ctx, db)
	if err != nil {
		return nil, err
	}
	if hw > max && !covered(hw) {
		return nil, fmt.Errorf("gap at tail: the seq high-water mark is %d but hot + archives only reach %d — events were lost", hw, max)
	}
	rep := &VerifyReport{Max: max, Hot: len(hot), Archived: archivedRows, Archives: len(archives), Pruned: prunedRows}
	// Coverage runs to the high-water mark, not the existing max: seqs in
	// (max, hw] exist in neither, so each must be policy-justified.
	top := max
	if hw > top {
		top = hw
	}
	if top > 0 {
		for s := int64(1); s <= top; s++ {
			switch {
			case counts[s] == 1:
			case counts[s] == 0 && covered(s):
			case counts[s] == 0:
				return nil, fmt.Errorf("gap at seq %d: the audit log is not reconstructable (hot %d rows, %d archive(s))", s, len(hot), len(archives))
			default:
				return nil, fmt.Errorf("overlap at seq %d (%d copies): the audit log is corrupted", s, counts[s])
			}
		}
	}
	hotCounts, err := store.HotBoardCounts(ctx, db, board)
	if err != nil {
		return nil, err
	}
	perBoard := make(map[string]int, len(hotCounts))
	for b, n := range hotCounts {
		perBoard[b] = n + archivedPerBoard[b]
	}
	for b := range archivedPerBoard {
		if _, ok := perBoard[b]; !ok {
			perBoard[b] = archivedPerBoard[b]
		}
	}
	rep.PerBoard = perBoard
	return rep, nil
}

// PruneReport is the outcome of one prune pass (also the CLI's output).
// Every archive examined is accounted for in exactly one list; a pass
// with window <= 0 lists nothing (the zero-behaviour gate).
type PruneReport struct {
	Window     string       `json:"window"`
	DryRun     bool         `json:"dry_run,omitempty"`
	Pruned     []PruneEntry `json:"pruned,omitempty"`
	Kept       []PruneEntry `json:"kept,omitempty"`
	Skipped    []PruneEntry `json:"skipped,omitempty"`
	WouldPrune []PruneEntry `json:"would_prune,omitempty"` // dry-run mode only
}

// PruneEntry is one archive in a PruneReport. Rows comes from the
// manifest; Reason is set on kept/skipped entries (a pruned entry has no
// reason — a prune is either done or reported as kept/skipped with why).
type PruneEntry struct {
	File   string `json:"file"`
	Rows   int    `json:"rows,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// Prune deletes the payloads of archives whose manifest date is strictly
// older than the window (plan M8 D4) — the retention half: Compact MOVES
// hot rows into archives, Prune bounds the archive dir itself.
//
// Deletion is manifest-gated, the mirror image of Compact's
// verify-before-delete: the payload is re-read from disk and verified
// against its manifest (sha256 of the stored gzipped bytes, row count)
// BEFORE anything is removed. On any mismatch the file is KEPT and the
// mismatch reported — the M7 D4 invariant, now against deletion.
//
// The manifest survives, marked pruned_at: it is the record that
// justifies the missing payload to Verify (a marked-pruned range is a
// policy hole, never an invisible gap).
//
//   - window <= 0: a no-op (zero behaviour change — the `--window 0`
//     regression gate, like --retention 0d).
//   - board == "": every archive is a candidate; else only that board's
//     single-board archives (a multi-board payload holds every board's
//     rows and cannot be separated per board — it is skipped with a
//     reason).
//   - dryRun: verifies and reports (would_prune), changes nothing.
//   - now is supplied by the caller — see the package comment.
//
// Idempotent: a marked-pruned archive whose payload is gone is skipped.
// A marked manifest with the payload still present (an interrupted
// prune) is re-verified and finished if it verifies; if it does not
// verify, it is kept and reported — never delete an unverified payload.
// Mark-then-delete is deliberate: a crash between the two leaves a
// marked manifest with the payload intact (the data still exists and the
// next prune finishes the job); the reverse order would leave an unmarked
// manifest with a missing payload, which Verify fails.
func Prune(db *store.DB, now time.Time, board string, window time.Duration, dryRun bool) (*PruneReport, error) {
	if window <= 0 {
		return &PruneReport{Window: window.String()}, nil
	}
	archives, err := ListArchives(db)
	if err != nil {
		return nil, err
	}
	rep := &PruneReport{Window: window.String(), DryRun: dryRun}
	for _, a := range archives {
		name := filepath.Base(a.Path)
		created, err := time.Parse(time.RFC3339Nano, a.Manifest.CreatedAt)
		if err != nil {
			rep.Kept = append(rep.Kept, PruneEntry{File: name, Rows: a.Manifest.Rows, Reason: "cannot determine the archive date (unparseable created_at) — inspect"})
			continue
		}
		if !created.Before(now.Add(-window)) {
			// Not strictly older than the window (an archive exactly at
			// the cutoff stays, matching Compact's window arithmetic).
			rep.Skipped = append(rep.Skipped, PruneEntry{File: name, Rows: a.Manifest.Rows, Reason: "within the window"})
			continue
		}
		if board != "" {
			if len(a.Manifest.PerBoard) != 1 {
				rep.Skipped = append(rep.Skipped, PruneEntry{File: name, Rows: a.Manifest.Rows, Reason: fmt.Sprintf("archive holds %d boards; prune it without --board", len(a.Manifest.PerBoard))})
				continue
			}
			var b string
			for k := range a.Manifest.PerBoard {
				b = k
			}
			if b != board {
				rep.Skipped = append(rep.Skipped, PruneEntry{File: name, Rows: a.Manifest.Rows, Reason: fmt.Sprintf("archive is for board %q, not %q", b, board)})
				continue
			}
		}
		if !fileExists(a.Path) {
			if a.Manifest.PrunedAt == "" {
				rep.Kept = append(rep.Kept, PruneEntry{File: name, Rows: a.Manifest.Rows, Reason: "payload missing and the manifest is unmarked — inspect (replay fails until the file is restored)"})
			} else {
				rep.Skipped = append(rep.Skipped, PruneEntry{File: name, Rows: a.Manifest.Rows, Reason: "already pruned"})
			}
			continue
		}
		rows, sum, err := readArchive(a.Path)
		if err != nil || hex.EncodeToString(sum[:]) != a.Manifest.SHA256 || len(rows) != a.Manifest.Rows {
			why := "verification failed — file kept"
			switch {
			case err != nil:
				why = fmt.Sprintf("unreadable payload (%v) — file kept", err)
			case hex.EncodeToString(sum[:]) != a.Manifest.SHA256:
				why = fmt.Sprintf("sha256 = %x, manifest says %s — file kept", sum, a.Manifest.SHA256)
			default:
				why = fmt.Sprintf("rows = %d, manifest says %d — file kept", len(rows), a.Manifest.Rows)
			}
			rep.Kept = append(rep.Kept, PruneEntry{File: name, Rows: a.Manifest.Rows, Reason: why})
			continue
		}
		if dryRun {
			rep.WouldPrune = append(rep.WouldPrune, PruneEntry{File: name, Rows: a.Manifest.Rows})
			continue
		}
		m := a.Manifest
		m.PrunedAt = now.UTC().Format(time.RFC3339Nano)
		mb, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			rep.Kept = append(rep.Kept, PruneEntry{File: name, Rows: m.Rows, Reason: fmt.Sprintf("mark the manifest: %v — file kept", err)})
			continue
		}
		if err := writeFileAtomic(a.MetaPath, append(mb, '\n')); err != nil {
			rep.Kept = append(rep.Kept, PruneEntry{File: name, Rows: m.Rows, Reason: fmt.Sprintf("mark the manifest: %v — file kept", err)})
			continue
		}
		if err := os.Remove(a.Path); err != nil {
			rep.Kept = append(rep.Kept, PruneEntry{File: name, Rows: m.Rows, Reason: fmt.Sprintf("manifest marked pruned but deleting the payload failed (%v) — re-run to finish", err)})
			continue
		}
		rep.Pruned = append(rep.Pruned, PruneEntry{File: name, Rows: m.Rows})
	}
	return rep, nil
}

// boardsFor resolves the boards one pass runs over (one named board, or
// every board).
func boardsFor(ctx context.Context, db *store.DB, board string) ([]*store.BoardRow, error) {
	if board != "" {
		b, err := store.GetBoard(ctx, db, board)
		if err != nil {
			return nil, err
		}
		if b == nil {
			return nil, fmt.Errorf("board %q not found", board)
		}
		return []*store.BoardRow{b}, nil
	}
	return store.ListBoards(ctx, db)
}

// endStatuses returns the workflow's end-role status keys (done/cancelled
// in the default workflows) — the "closed task" half of eligibility.
func endStatuses(workflowJSON string) ([]string, error) {
	var wf model.Workflow
	if err := json.Unmarshal([]byte(workflowJSON), &wf); err != nil {
		return nil, fmt.Errorf("parse workflow: %w", err)
	}
	var out []string
	for _, s := range wf.Statuses {
		if s.Role == model.RoleEnd {
			out = append(out, s.Key)
		}
	}
	return out, nil
}

// writeArchive writes the gzipped JSONL archive + its manifest sidecar
// (both tmp+rename in the DB directory, so a crash leaves no half-written
// archive) and returns the archive path and manifest.
//
// File layout (plan M7 §4.5): <db-dir>/<db>.archive-<UTC date>.jsonl.gz,
// and on a same-day collision <db>.archive-<UTC date>-2.jsonl.gz, -3, …
// (several compactions a day must never overwrite).
func writeArchive(db *store.DB, now time.Time, cands []store.RetentionCandidate) (string, Manifest, error) {
	dir := filepath.Dir(db.Path)
	base := ArchiveBaseName(db)
	day := now.UTC().Format("2006-01-02")
	name := fmt.Sprintf("%s%s.jsonl.gz", base, day)
	for i := 2; fileExists(filepath.Join(dir, name)); i++ {
		name = fmt.Sprintf("%s%s-%d.jsonl.gz", base, day, i)
	}
	path := filepath.Join(dir, name)

	perBoard := map[string][2]int64{}
	for _, c := range cands {
		r, ok := perBoard[c.Board]
		if !ok {
			r = [2]int64{c.Seq, c.Seq}
		} else {
			if c.Seq < r[0] {
				r[0] = c.Seq
			}
			if c.Seq > r[1] {
				r[1] = c.Seq
			}
		}
		perBoard[c.Board] = r
	}

	err := writeGzipFile(path, func(w io.Writer) error {
		enc := json.NewEncoder(w)
		for _, c := range cands {
			ae, err := toArchiveEvent(c)
			if err != nil {
				return err
			}
			if err := enc.Encode(ae); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", Manifest{}, fmt.Errorf("write archive %s: %w", name, err)
	}
	sum, err := sha256File(path)
	if err != nil {
		os.Remove(path)
		return "", Manifest{}, err
	}
	m := Manifest{
		CreatedAt: now.UTC().Format(time.RFC3339Nano),
		SourceDB:  filepath.Base(db.Path),
		Rows:      len(cands),
		PerBoard:  perBoard,
		SHA256:    hex.EncodeToString(sum[:]),
	}
	mb, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		os.Remove(path)
		return "", Manifest{}, err
	}
	if err := writeFileAtomic(path+".meta.json", append(mb, '\n')); err != nil {
		os.Remove(path)
		return "", Manifest{}, err
	}
	return path, m, nil
}

func toArchiveEvent(c store.RetentionCandidate) (archiveEvent, error) {
	var data any
	if err := json.Unmarshal([]byte(c.DataJSON), &data); err != nil {
		return archiveEvent{}, fmt.Errorf("seq %d: parse data: %w", c.Seq, err)
	}
	if data == nil {
		data = map[string]any{}
	}
	taskID := c.TaskID
	ae := archiveEvent{
		Seq:    c.Seq,
		Board:  c.Board,
		TaskID: &taskID,
		Kind:   c.Kind,
		Actor:  c.Actor,
		Data:   data,
		At:     c.At,
	}
	if c.TaskKey != "" {
		k := c.TaskKey
		ae.TaskKey = &k
	}
	return ae, nil
}

// verifyArchiveFromDisk re-reads the just-written archive FROM DISK and
// proves it carries exactly the candidate set: sha256 of the gzipped
// bytes, row count, every row a candidate (board included), no missing
// seqs, and per-board ranges matching the manifest. It is a package-level
// var so the tests can inject a failure and prove the hot rows survive a
// failed verify.
var verifyArchiveFromDisk = func(path string, m Manifest, cands []store.RetentionCandidate) error {
	rows, sum, err := readArchive(path)
	if err != nil {
		return err
	}
	if hex.EncodeToString(sum[:]) != m.SHA256 {
		return fmt.Errorf("sha256 of archive bytes = %x, manifest says %s", sum, m.SHA256)
	}
	if len(rows) != m.Rows {
		return fmt.Errorf("archive rows = %d, manifest says %d", len(rows), m.Rows)
	}
	want := make(map[int64]string, len(cands)) // seq -> board
	for _, c := range cands {
		want[c.Seq] = c.Board
	}
	seen := make(map[int64]bool, len(rows))
	perBoard := map[string][2]int64{}
	for i, ae := range rows {
		if b, ok := want[ae.Seq]; !ok {
			return fmt.Errorf("row %d: seq %d is not a candidate", i, ae.Seq)
		} else if b != ae.Board {
			return fmt.Errorf("row %d: seq %d board = %q, candidate says %q", i, ae.Seq, ae.Board, b)
		}
		seen[ae.Seq] = true
		r, ok := perBoard[ae.Board]
		if !ok {
			r = [2]int64{ae.Seq, ae.Seq}
		} else {
			if ae.Seq < r[0] {
				r[0] = ae.Seq
			}
			if ae.Seq > r[1] {
				r[1] = ae.Seq
			}
		}
		perBoard[ae.Board] = r
	}
	for seq := range want {
		if !seen[seq] {
			return fmt.Errorf("seq %d missing from archive", seq)
		}
	}
	if len(perBoard) != len(m.PerBoard) {
		return fmt.Errorf("per-board boards = %d, manifest says %d", len(perBoard), len(m.PerBoard))
	}
	for b, r := range perBoard {
		if mr, ok := m.PerBoard[b]; !ok || mr != r {
			return fmt.Errorf("per-board range for %q = %v, manifest says %v", b, r, m.PerBoard[b])
		}
	}
	return nil
}

// readArchive decodes every row of the archive from disk and returns the
// rows plus the sha256 of the GZIPPED FILE BYTES (the unit the manifest
// pins — the file as stored, not the payload). On a decode failure the
// sha is STILL returned (it is computed before decoding), so callers can
// report the pinned-hash mismatch first — a corrupt file fails its sha
// check, which is the contract the manifest promises.
func readArchive(path string) ([]archiveEvent, [32]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, [32]byte{}, err
	}
	sum := sha256.Sum256(raw)
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, sum, fmt.Errorf("gzip: %w", err)
	}
	defer gz.Close()
	dec := json.NewDecoder(gz)
	var out []archiveEvent
	for {
		var ae archiveEvent
		if err := dec.Decode(&ae); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, sum, fmt.Errorf("decode row %d: %w", len(out), err)
		}
		out = append(out, ae)
	}
	return out, sum, nil
}

func sha256File(path string) ([32]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return [32]byte{}, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return [32]byte{}, err
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// writeGzipFile writes a gzipped file atomically (tmp+rename). The gzip
// writer's zero-value header leaves the MTIME field unset (section 2.3.1:
// zero = modified time not set), so the archive bytes are a pure function
// of their content: the same rows, re-archived, produce byte-identical
// archives — the sha256 in the manifest is a stable anchor for backup
// parity over years, not a property of the moment of archiving.
func writeGzipFile(path string, write func(w io.Writer) error) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(f)
	if err := write(gz); err != nil {
		gz.Close()
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := gz.Close(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
