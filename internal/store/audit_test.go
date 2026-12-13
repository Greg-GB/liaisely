// SPDX-License-Identifier: AGPL-3.0-only

// audit_test.go — store-level defaults of the audit helper (LIA-163).
package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestAppendAuditTxDefaults(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	err = WriteTx(ctx, db, func(tx *sql.Tx) error {
		_, err := AppendAuditTx(ctx, tx, "some-kind", "", "", time.Now())
		return err
	})
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	var board, actor, data string
	if err := db.QueryRowContext(ctx,
		`SELECT board, actor, data_json FROM events WHERE kind='some-kind'`).
		Scan(&board, &actor, &data); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if board != "" || actor != "unknown" || data != "{}" {
		t.Fatalf("audit defaults = board %q actor %q data %q, want \"\" unknown {}", board, actor, data)
	}
}
