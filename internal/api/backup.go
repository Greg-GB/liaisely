// SPDX-License-Identifier: AGPL-3.0-only

// backup.go — the consistent online backup route (LIA-252): the
// operator's no-stop copy of the whole board DB. The stop-copy path
// (docs/operations.md) stays the documented fallback; this route is the
// primary. It is an admin route (auth.go): the operator's shared token
// opens it in strict mode, and a personal (agent) token cannot pull the
// board's database.
package api

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// handleBackup serves one consistent snapshot of the whole database as
// application/octet-stream: VACUUM INTO to a temp file (the live server
// keeps serving — no stop), then the temp file streamed to the client
// and removed. The snapshot passes the I5 parity law at the store level
// (internal/store/backup_test.go): restore it and it serves the state it
// captured.
func (s *Server) handleBackup(w http.ResponseWriter, r *http.Request) {
	// The admin-surface law (auth.go): the shared token opens this route
	// in strict mode; a personal (agent) token is refused here — the
	// board's whole database is operator data, not work data. Tokenless
	// (loopback-only by the §21 startup rule) passes, like every admin
	// route.
	if !s.requireSharedToken(w, r) {
		return
	}
	ctx := r.Context()
	tmp, err := os.CreateTemp("", "liaisely-backup-*.db")
	if err != nil {
		s.writeError(w, model.Internalf("backup temp file: %v", err))
		return
	}
	path := tmp.Name()
	tmp.Close()
	defer os.Remove(path) // every failure path (and the success one) cleans up
	if err := store.Backup(ctx, s.db, path); err != nil {
		s.writeError(w, model.Internalf("backup: %v", err))
		return
	}
	fi, err := os.Stat(path)
	if err != nil {
		s.writeError(w, model.Internalf("backup: %v", err))
		return
	}
	name := store.SnapshotName(s.backupStamp())
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	w.Header().Set("Content-Length", fmt.Sprint(fi.Size()))
	f, err := os.Open(path)
	if err != nil {
		s.writeError(w, model.Internalf("backup: %v", err))
		return
	}
	defer f.Close()
	if _, err := io.Copy(w, f); err != nil {
		// The client went away mid-stream: the headers are already out,
		// there is nothing left to send, and the defer removes the temp.
		return
	}
	s.log.Info("backup", "bytes", fi.Size(), "to", r.RemoteAddr)
}

// backupStamp is the snapshot's file stamp (the same UTC second shape the
// serve job's names use, store.SnapshotName): the injected clock when
// set (the test hook can then name the expected download), else the wall
// clock.
func (s *Server) backupStamp() string {
	now := time.Now()
	if s.cfg.Clock != nil {
		now = s.cfg.Clock.Now()
	}
	return now.UTC().Format("20060102T150405Z")
}
