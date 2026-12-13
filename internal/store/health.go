// SPDX-License-Identifier: AGPL-3.0-only

// health.go — the event-log reads for the board health probe
// (LIA-465, docs/engine-features.md). The gapless law itself is
// retention.Verify (the M5/M6 "1..N" gate across the hot/archive
// boundary) — the probe reuses it; this file only carries the
// oldest-event read the retention check needs.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// OldestEventAt returns the oldest hot event's time (retention check:
// an oldest event older than the effective window means the compaction
// pass is behind). (time.Time, false) for an empty log.
func OldestEventAt(ctx context.Context, db Queryer) (time.Time, bool, error) {
	var at string
	err := db.QueryRowContext(ctx, `SELECT at FROM events ORDER BY seq LIMIT 1`).Scan(&at)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, fmt.Errorf("oldest event: %w", err)
	}
	t, err := parseText(at)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("oldest event: %w", err)
	}
	return t, true, nil
}
