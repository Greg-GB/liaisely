// SPDX-License-Identifier: AGPL-3.0-only

// audit.go — durable audit events for destructive server-configuration
// operations (LIA-163): token mint/revoke, agent capability changes, and
// board/task/agent deletes. These routes bypass the engine (they are
// server configuration, not board law), so before this change they wrote
// nothing durable — only stdout slog and a best-effort OTLP push that
// drops when its queue is full.
//
// The audit rows carry board="": they live in the GLOBAL event log
// (GET /api/v1/events with no board= filter) and never in any board's
// log, so who/stats/log and every per-board stream are untouched —
// exactly the M6 §5 regression boundary token management has always held.
package store

import (
	"context"
	"database/sql"
	"time"
)

// AppendAuditTx writes one audit event inside the caller's WriteTx, so the
// audit row commits or rolls back together with the mutation it records.
// actor is the authenticated caller (shared-token requests carry their
// X-Agent; local CLI callers pass "cli").
func AppendAuditTx(ctx context.Context, tx *sql.Tx, kind, actor, dataJSON string, now time.Time) (int64, error) {
	if dataJSON == "" {
		dataJSON = "{}"
	}
	if actor == "" {
		actor = "unknown"
	}
	return AppendEvent(ctx, tx, "", nil, kind, actor, dataJSON, now)
}
