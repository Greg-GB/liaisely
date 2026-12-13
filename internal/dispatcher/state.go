// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// state.go — the dispatcher's own durable state: a separate SQLite file,
// never the board DB (plan M6 §4.1: "Never written to the board DB — the
// dispatcher stays a pure client of the REST face").
//
// Tables:
//
//	cursors      — event cursor per scope (board key or "*"); restart-safe
//	deliveries   — one row per delivery DECISION (the audit log);
//	                   suppressed decisions are first-class rows too
//	review_since — when each task last entered review (R1 idempotency,
//	                   R2/R3 aging clock)
//	pending      — dispatcher mentions awaiting a reply (R5)
//	rr           — round-robin pointer for work-ready targeting (R4)
//
// Concurrency: the dispatcher serializes every write behind its single
// rule-evaluation lock, and the handle is one connection (same pragmas as
// the board store), so "single writer" is a property of the pool.
package dispatcher

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

const stateSchema = `
CREATE TABLE IF NOT EXISTS cursors (
  scope TEXT PRIMARY KEY,
  seq   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS deliveries (
  id      INTEGER PRIMARY KEY AUTOINCREMENT,
  ts      TEXT NOT NULL,
  rule    TEXT NOT NULL,
  board   TEXT NOT NULL,
  task    TEXT NOT NULL DEFAULT '',
  agent   TEXT NOT NULL DEFAULT '',
  layer   TEXT NOT NULL,
  channel TEXT NOT NULL DEFAULT '',
  status  TEXT NOT NULL,
  detail  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_deliveries_agent ON deliveries (agent, ts);
CREATE INDEX IF NOT EXISTS idx_deliveries_lookup ON deliveries (rule, board, task, agent, id);
CREATE TABLE IF NOT EXISTS review_since (
  board TEXT NOT NULL,
  task  TEXT NOT NULL,
  since TEXT NOT NULL,
  PRIMARY KEY (board, task)
);
CREATE TABLE IF NOT EXISTS pending (
  board      TEXT NOT NULL,
  agent      TEXT NOT NULL,
  task       TEXT NOT NULL,
  comment_id INTEGER NOT NULL,
  ts         TEXT NOT NULL,
  attempts   INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (board, agent, task)
);
CREATE TABLE IF NOT EXISTS rr (
  board       TEXT PRIMARY KEY,
  agent_index INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS triaged (
  board TEXT NOT NULL,
  task  TEXT NOT NULL,
  seq   INTEGER NOT NULL,
  ts    TEXT NOT NULL,
  PRIMARY KEY (board, task, seq)
);
`

// State is the dispatcher's private SQLite state.
type State struct {
	*sql.DB
	Path string
}

// Open opens (creating if needed) the dispatcher state file with the same
// pragmas as the board store: WAL, busy timeout, one writer connection.
func Open(path string) (*State, error) {
	dsn := "file:" + path +
		"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_txlock=immediate"
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open dispatcher state: %w", err)
	}
	raw.SetMaxOpenConns(1)
	if _, err := raw.Exec(stateSchema); err != nil {
		raw.Close()
		return nil, fmt.Errorf("create dispatcher schema: %w", err)
	}
	return &State{DB: raw, Path: path}, nil
}

// Close closes the state file.
func (s *State) Close() error { return s.DB.Close() }

// ---- delivery log -----------------------------------------------------------

// Delivery is one delivery-log row: a complete decision about one
// notification layer. A row exists for every decision — including the
// ones the dispatcher declined (Suppressed rows carry the reason in
// Detail) — because an audit trail that hides its own suppressions is an
// audit trail that hides its own bugs (plan M6 §7.4).
type Delivery struct {
	ID      int64     `json:"id"`
	Ts      time.Time `json:"ts"`
	Rule    string    `json:"rule"`
	Board   string    `json:"board"`
	Task    string    `json:"task,omitempty"`
	Agent   string    `json:"agent,omitempty"`
	Layer   string    `json:"layer"`
	Channel string    `json:"channel,omitempty"`
	Status  string    `json:"status"`
	Detail  string    `json:"detail,omitempty"`
}

// Delivery layers (plan M6 §2.5: two-layer delivery).
const (
	LayerComment = "comment" // layer 1: the durable mention comment
	LayerWake    = "wake"    // layer 2: the channel wake (best effort)
)

// Delivery statuses. The first four are plan M6 §4.1's set; Failed is the
// one extension the plan's set needed (a layer-1 post the board refused).
const (
	Delivered   = "delivered"    // layer 1 posted / channel consumed the wake
	Queued      = "queued"       // channel accepted; consumption pending
	ChannelDown = "channel_down" // channel unreachable or refused the wake
	Suppressed  = "suppressed"   // the dispatcher declined to push (Detail = reason)
	Failed      = "failed"       // layer 1 post failed (Detail = error)
)

// RecordDelivery appends one delivery row and returns its id.
func (s *State) RecordDelivery(ctx context.Context, d Delivery) (int64, error) {
	res, err := s.DB.ExecContext(ctx,
		`INSERT INTO deliveries (ts, rule, board, task, agent, layer, channel, status, detail)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		textTime(d.Ts), d.Rule, d.Board, d.Task, d.Agent,
		d.Layer, d.Channel, d.Status, d.Detail)
	if err != nil {
		return 0, fmt.Errorf("record delivery: %w", err)
	}
	id, _ := res.LastInsertId()
	return id, nil
}

// ListDeliveries returns the newest n rows (0 = all), newest first.
func (s *State) ListDeliveries(ctx context.Context, n int) ([]Delivery, error) {
	q := `SELECT id, ts, rule, board, task, agent, layer, channel, status, detail
		  FROM deliveries ORDER BY id DESC`
	if n > 0 {
		q += " LIMIT " + fmt.Sprint(n)
	}
	rows, err := s.DB.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list deliveries: %w", err)
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		var d Delivery
		var ts string
		if err := rows.Scan(&d.ID, &ts, &d.Rule, &d.Board, &d.Task, &d.Agent,
			&d.Layer, &d.Channel, &d.Status, &d.Detail); err != nil {
			return nil, fmt.Errorf("scan delivery: %w", err)
		}
		d.Ts = parseStateTime(ts)
		out = append(out, d)
	}
	return out, rows.Err()
}

// LastDelivery returns the newest row matching (rule, board, task, agent),
// any status.
func (s *State) LastDelivery(ctx context.Context, rule, board, task, agent string) (Delivery, bool, error) {
	var d Delivery
	var ts string
	err := s.DB.QueryRowContext(ctx,
		`SELECT id, ts, rule, board, task, agent, layer, channel, status, detail
		 FROM deliveries WHERE rule = ? AND board = ? AND task = ? AND agent = ?
		 ORDER BY id DESC LIMIT 1`, rule, board, task, agent).
		Scan(&d.ID, &ts, &d.Rule, &d.Board, &d.Task, &d.Agent,
			&d.Layer, &d.Channel, &d.Status, &d.Detail)
	if err == sql.ErrNoRows {
		return Delivery{}, false, nil
	}
	if err != nil {
		return Delivery{}, false, fmt.Errorf("last delivery: %w", err)
	}
	d.Ts = parseStateTime(ts)
	return d, true, nil
}

// LastEffectiveDelivery returns the newest row for (rule, board, task,
// agent) whose push actually reached the agent's attention:
// layer-1 delivered, or layer-2 queued/channel_down (the comment posted;
// the wake did or did not land). Suppressed and Failed rows are NOT
// effective — a declined or failed push must not extend the cooldown, or
// the next eligible push would silently wait out the whole window.
func (s *State) LastEffectiveDelivery(ctx context.Context, rule, board, task, agent string) (Delivery, bool, error) {
	var d Delivery
	var ts string
	err := s.DB.QueryRowContext(ctx,
		`SELECT id, ts, rule, board, task, agent, layer, channel, status, detail
		 FROM deliveries WHERE rule = ? AND board = ? AND task = ? AND agent = ?
		   AND status IN ('delivered', 'queued', 'channel_down')
		 ORDER BY id DESC LIMIT 1`, rule, board, task, agent).
		Scan(&d.ID, &ts, &d.Rule, &d.Board, &d.Task, &d.Agent,
			&d.Layer, &d.Channel, &d.Status, &d.Detail)
	if err == sql.ErrNoRows {
		return Delivery{}, false, nil
	}
	if err != nil {
		return Delivery{}, false, fmt.Errorf("last effective delivery: %w", err)
	}
	d.Ts = parseStateTime(ts)
	return d, true, nil
}

// ClaimWarned reports whether the claim identified by marker already has
// an effective push of rule: the once-per-claim law (plan M8 §5 D6). R6
// pins the claim's identity — its claim_expires_at — into the layer-1
// delivery's detail (the notify extra), and reads it back here: a second
// tick in the window finds the row and suppresses, while a lapsed-then-
// reclaimed claim (new expiry, new marker) is a new claim and may be
// warned again. Suppressed and Failed rows are not effective (see
// LastEffectiveDelivery).
func (s *State) ClaimWarned(ctx context.Context, rule, board, task, agent, marker string) (bool, error) {
	var n int
	err := s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM deliveries
		 WHERE rule = ? AND board = ? AND task = ? AND agent = ?
		   AND status IN ('delivered', 'queued', 'channel_down')
		   AND detail LIKE '%' || ?`,
		rule, board, task, agent, marker).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("claim warned: %w", err)
	}
	return n > 0, nil
}

// CountDeliveredSince counts effective layer-1 pushes (status 'delivered',
// layer 'comment') at or since ts. agent "" counts any agent. These rows
// are the rate-cap counter: one push = one delivered comment, and declined
// or failed pushes do not count (they have not reached anyone).
func (s *State) CountDeliveredSince(ctx context.Context, agent string, since time.Time) (int, error) {
	q := `SELECT COUNT(*) FROM deliveries
		  WHERE layer = 'comment' AND status = 'delivered' AND ts >= ?`
	args := []any{textTime(since)}
	if agent != "" {
		q += " AND agent = ?"
		args = append(args, agent)
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("count deliveries: %w", err)
	}
	return n, nil
}

// ---- cursors ----------------------------------------------------------------

// Cursor returns the event cursor for scope, if set.
func (s *State) Cursor(ctx context.Context, scope string) (int64, bool) {
	var seq int64
	err := s.DB.QueryRowContext(ctx,
		"SELECT seq FROM cursors WHERE scope = ?", scope).Scan(&seq)
	if err == sql.ErrNoRows {
		return 0, false
	}
	if err != nil {
		return 0, false
	}
	return seq, true
}

// SetCursor persists the cursor for scope. Monotonic: a lower seq is
// ignored (a late duplicate batch must not move the cursor back). One
// atomic upsert: no read-then-write, so no error class (a canceled
// context among them) can steer the write into the insert path against
// an existing scope — the old read-then-write lost the advance that way
// (the clean-shutdown cursor loss, LIA-116).
func (s *State) SetCursor(ctx context.Context, scope string, seq int64) error {
	if _, err := s.DB.ExecContext(ctx,
		`INSERT INTO cursors (scope, seq) VALUES (?, ?)
		 ON CONFLICT(scope) DO UPDATE SET seq = MAX(cursors.seq, excluded.seq)`,
		scope, seq); err != nil {
		return fmt.Errorf("set cursor: %w", err)
	}
	return nil
}

// ListCursors returns every cursor (status command).
func (s *State) ListCursors(ctx context.Context) (map[string]int64, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT scope, seq FROM cursors")
	if err != nil {
		return nil, fmt.Errorf("list cursors: %w", err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var scope string
		var seq int64
		if err := rows.Scan(&scope, &seq); err != nil {
			return nil, fmt.Errorf("scan cursor: %w", err)
		}
		out[scope] = seq
	}
	return out, rows.Err()
}

// ---- review_since -------------------------------------------------------------

// ReviewSince returns when task last entered review, if tracked.
func (s *State) ReviewSince(ctx context.Context, board, task string) (time.Time, bool) {
	var since string
	err := s.DB.QueryRowContext(ctx,
		"SELECT since FROM review_since WHERE board = ? AND task = ?", board, task).Scan(&since)
	if err == sql.ErrNoRows {
		return time.Time{}, false
	}
	if err != nil {
		return time.Time{}, false
	}
	return parseStateTime(since), true
}

// SetReviewSince records the review-entry time for task.
func (s *State) SetReviewSince(ctx context.Context, board, task string, t time.Time) error {
	if _, err := s.DB.ExecContext(ctx,
		`INSERT INTO review_since (board, task, since) VALUES (?, ?, ?)
		 ON CONFLICT(board, task) DO UPDATE SET since = excluded.since`,
		board, task, textTime(t)); err != nil {
		return fmt.Errorf("set review_since: %w", err)
	}
	return nil
}

// ClearReviewSince drops the aging clock (the task left review).
func (s *State) ClearReviewSince(ctx context.Context, board, task string) error {
	if _, err := s.DB.ExecContext(ctx,
		"DELETE FROM review_since WHERE board = ? AND task = ?", board, task); err != nil {
		return fmt.Errorf("clear review_since: %w", err)
	}
	return nil
}

// ReviewSinceRow is one review-since entry (status command).
type ReviewSinceRow struct {
	Board string    `json:"board"`
	Task  string    `json:"task"`
	Since time.Time `json:"since"`
}

// ListReviewSince returns every tracked review (status command).
func (s *State) ListReviewSince(ctx context.Context) ([]ReviewSinceRow, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT board, task, since FROM review_since ORDER BY board, task")
	if err != nil {
		return nil, fmt.Errorf("list review_since: %w", err)
	}
	defer rows.Close()
	var out []ReviewSinceRow
	for rows.Next() {
		var r ReviewSinceRow
		var since string
		if err := rows.Scan(&r.Board, &r.Task, &since); err != nil {
			return nil, fmt.Errorf("scan review_since: %w", err)
		}
		r.Since = parseStateTime(since)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- pending (R5) -------------------------------------------------------------

// Pending is one dispatcher mention awaiting a reply from the mentioned
// agent: the mention's comment id plus the age clock and the re-ping
// counter.
type Pending struct {
	Board     string    `json:"board"`
	Agent     string    `json:"agent"`
	Task      string    `json:"task"`
	CommentID int64     `json:"comment_id"`
	Ts        time.Time `json:"ts"`
	Attempts  int       `json:"attempts"`
}

// UpsertPending records (or refreshes) the pending mention for
// (board, agent, task). Refreshing replaces the comment id, the clock, and
// the counter with the caller's values — a re-ping passes attempts+1, a
// first mention passes 0.
func (s *State) UpsertPending(ctx context.Context, p Pending) error {
	if _, err := s.DB.ExecContext(ctx,
		`INSERT INTO pending (board, agent, task, comment_id, ts, attempts)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(board, agent, task) DO UPDATE SET comment_id = excluded.comment_id,
		               ts = excluded.ts, attempts = excluded.attempts`,
		p.Board, p.Agent, p.Task, p.CommentID, textTime(p.Ts), p.Attempts); err != nil {
		return fmt.Errorf("upsert pending: %w", err)
	}
	return nil
}

// ListPending returns every pending mention (status command + R5 scan).
func (s *State) ListPending(ctx context.Context) ([]Pending, error) {
	rows, err := s.DB.QueryContext(ctx,
		"SELECT board, agent, task, comment_id, ts, attempts FROM pending ORDER BY board, task")
	if err != nil {
		return nil, fmt.Errorf("list pending: %w", err)
	}
	defer rows.Close()
	var out []Pending
	for rows.Next() {
		var p Pending
		var ts string
		if err := rows.Scan(&p.Board, &p.Agent, &p.Task, &p.CommentID, &ts, &p.Attempts); err != nil {
			return nil, fmt.Errorf("scan pending: %w", err)
		}
		p.Ts = parseStateTime(ts)
		out = append(out, p)
	}
	return out, rows.Err()
}

// ClearPending drops a pending mention (answered, or max re-pings reached).
func (s *State) ClearPending(ctx context.Context, board, agent, task string) error {
	if _, err := s.DB.ExecContext(ctx,
		"DELETE FROM pending WHERE board = ? AND agent = ? AND task = ?", board, agent, task); err != nil {
		return fmt.Errorf("clear pending: %w", err)
	}
	return nil
}

// ---- round robin (R4) -----------------------------------------------------------

// NextRR returns the current round-robin index for board (in [0, n)) and
// advances the stored pointer by one. The index is absolute (not mod n),
// so the pointer stays stable while the idle set grows or shrinks.
func (s *State) NextRR(ctx context.Context, board string, n int) (int, error) {
	var idx int
	err := s.DB.QueryRowContext(ctx,
		"SELECT agent_index FROM rr WHERE board = ?", board).Scan(&idx)
	if err == sql.ErrNoRows {
		idx = 0
	} else if err != nil {
		return 0, fmt.Errorf("rr read: %w", err)
	}
	pick := idx % n
	if _, err := s.DB.ExecContext(ctx,
		`INSERT INTO rr (board, agent_index) VALUES (?, ?)
		 ON CONFLICT(board) DO UPDATE SET agent_index = excluded.agent_index`,
		board, idx+1); err != nil {
		return 0, fmt.Errorf("rr write: %w", err)
	}
	return pick, nil
}

// RRPointer reads the per-board round-robin pointer WITHOUT advancing it
// (plan M7 §4.2, T1: the triage tie-break reads the pointer the same way
// R4 consumes it, but triage is advisory and must never consume RR state).
func (s *State) RRPointer(ctx context.Context, board string) (int, error) {
	var idx int
	err := s.DB.QueryRowContext(ctx,
		"SELECT agent_index FROM rr WHERE board = ?", board).Scan(&idx)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		// read-only helper: the error is real, wrap it
		return 0, fmt.Errorf("rr read: %w", err)
	}
	return idx, nil
}

// ---- delete-surface GC (plan M7 §4.6, D5) ------------------------------------

// PruneGoneBoards drops the per-board state of boards that are no longer
// listed: the rr pointer, review clocks, pending mentions, triage
// idempotency rows, and any per-board cursor (scope != "*").
//
// Why it is safe: every rule iterates LIVE boards (scopedBoards), so a
// row for a deleted board is inert — it is only read through a board the
// rules just listed. The prune removes the leak, not a correctness
// hazard. The "*" cursor (the global stream) is kept: it is not
// per-board. deliveries (the audit log) is NEVER pruned: reconstructable
// forever, like the board's own event table.
//
// Called from the tick of a global-scope dispatcher, once per period.
func (s *State) PruneGoneBoards(ctx context.Context, existing []string) error {
	// NOT IN with an empty list is invalid SQL; with zero boards every
	// per-board row is gone (1=1), so the guard deletes ALL, not none.
	where := "1=1"
	args := make([]any, 0, len(existing))
	if len(existing) > 0 {
		where = "board NOT IN (" + placeholders(len(existing)) + ")"
		for _, k := range existing {
			args = append(args, k)
		}
	}
	for _, table := range []string{"rr", "review_since", "pending", "triaged"} {
		if _, err := s.DB.ExecContext(ctx, "DELETE FROM "+table+" WHERE "+where, args...); err != nil {
			return fmt.Errorf("prune %s: %w", table, err)
		}
	}
	cursorWhere := "scope != '*'"
	cursorArgs := make([]any, 0, len(existing))
	if len(existing) > 0 {
		cursorWhere += " AND scope NOT IN (" + placeholders(len(existing)) + ")"
		for _, k := range existing {
			cursorArgs = append(cursorArgs, k)
		}
	}
	if _, err := s.DB.ExecContext(ctx,
		"DELETE FROM cursors WHERE "+cursorWhere, cursorArgs...); err != nil {
		return fmt.Errorf("prune cursors: %w", err)
	}
	return nil
}

func placeholders(n int) string {
	b := make([]byte, 0, 2*n-1)
	for i := 0; i < n; i++ {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, '?')
	}
	return string(b)
}

// ---- triage idempotency (T1, plan M7 §4.2) -----------------------------------

// Triaged reports whether the (board, task, event-seq) triage was already
// applied. T1 fires once per triggering event (a create, or one relabel);
// the event seq is the idempotency key, so a replayed tail of the stream
// re-fires nothing (the dispatcher's crash-safety contract).
func (s *State) Triaged(ctx context.Context, board, task string, seq int64) (bool, error) {
	var n int
	err := s.DB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM triaged WHERE board = ? AND task = ? AND seq = ?",
		board, task, seq).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("triaged read: %w", err)
	}
	return n > 0, nil
}

// MarkTriaged records that the (board, task, event-seq) triage was applied.
func (s *State) MarkTriaged(ctx context.Context, board, task string, seq int64, now time.Time) error {
	_, err := s.DB.ExecContext(ctx,
		`INSERT INTO triaged (board, task, seq, ts) VALUES (?, ?, ?, ?)
		 ON CONFLICT(board, task, seq) DO NOTHING`,
		board, task, seq, textTime(now))
	if err != nil {
		return fmt.Errorf("mark triaged: %w", err)
	}
	return nil
}

// ---- time helpers -------------------------------------------------------------

// Timestamps are stored as RFC3339Nano UTC text (the board's convention:
// "Timestamps are UTC RFC3339 everywhere").
func textTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseStateTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}
