// SPDX-License-Identifier: AGPL-3.0-only

// store.go implements the A2A SDK's taskstore.Store over the a2a_tasks join
// table. The board's tasks table stays the source of truth for board
// operations; this store maintains the A2A2A id space (see package doc).
//
// Self-healing: Get re-derives the A2A-side state from the LIVE board task
// and repairs the join row when they diverge. This is what makes cross-face
// propagation coherent even after a restart or a missed event: any read
// converges on the board's truth. List is deliberately cheap (no per-row
// self-heal) and relies on the Bridge to keep rows current.
package a2aserver

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/store"
)

// Store implements taskstore.Store over the join table.
type Store struct {
	core *logic.Core
	db   *store.DB
}

// NewStore builds the A2A task store.
func NewStore(db *store.DB, core *logic.Core) *Store {
	return &Store{core: core, db: db}
}

// Create inserts a new join row. The board task must already exist and carry
// the matching a2a_id (the executor stamps it at creation), so the metadata
// must carry the board link. Returns taskstore.ErrTaskAlreadyExists on a
// duplicate a2a_id.
func (s *Store) Create(ctx context.Context, task *a2a.Task) (taskstore.TaskVersion, error) {
	board, taskKey, ok := boardLink(task.Metadata)
	if !ok {
		return 0, fmt.Errorf("a2a task %q metadata is missing %s/%s", task.ID, metaBoard, metaTaskKey)
	}
	now := time.Now().UTC()
	if task.Status.Timestamp != nil {
		now = *task.Status.Timestamp
	}
	row := &store.A2ATaskRow{
		A2AID:       string(task.ID),
		ContextID:   task.ContextID,
		Board:       board,
		TaskKey:     taskKey,
		StatusState: string(task.Status.State),
		StatusAt:    now,
		UserMessage: "null",
		Version:     0, // initial: no updates yet
		CreatedAt:   now,
	}
	if len(task.History) > 0 {
		if b, err := json.Marshal(task.History[0]); err == nil {
			row.UserMessage = string(b)
		}
	}
	err := store.WriteTx(ctx, s.db, func(tx *sql.Tx) error {
		existing, err := store.GetA2ATask(ctx, tx, row.A2AID)
		if err != nil {
			return err
		}
		if existing != nil {
			return taskstore.ErrTaskAlreadyExists
		}
		return store.CreateA2ATask(ctx, tx, row)
	})
	if err != nil {
		return 0, err
	}
	return 0, nil
}

// Update applies one A2A event to the join row with OCC: the row's version
// must match update.PrevVersion.
//
//	a2a.Task / TaskStatusUpdateEvent → status_state/status_at update
//	a2a.Message                     → history append
//	a2a.TaskArtifactUpdateEvent     → no-op (the board has no artifact concept)
//
// Maps the store's join errors to the SDK sentinels (ErrTaskNotFound,
// ErrConcurrentModification) so the server stack's OCC retry works.
func (s *Store) Update(ctx context.Context, update *taskstore.UpdateRequest) (taskstore.TaskVersion, error) {
	id := string(update.Task.ID)
	var (
		state   string
		msgJSON string
		at      time.Time
	)
	switch ev := update.Event.(type) {
	case *a2a.Task:
		state = string(ev.Status.State)
		if ev.Status.Timestamp != nil {
			at = *ev.Status.Timestamp
		}
	case *a2a.TaskStatusUpdateEvent:
		state = string(ev.Status.State)
		if ev.Status.Timestamp != nil {
			at = *ev.Status.Timestamp
		}
	case *a2a.Message:
		b, err := json.Marshal(ev)
		if err != nil {
			return 0, a2a.NewError(a2a.ErrInternalError, "encode history message: "+err.Error())
		}
		msgJSON = string(b)
	case *a2a.TaskArtifactUpdateEvent:
		// The board has no artifact concept: the event still reaches
		// subscribers via the event queue, the join row keeps its state.
	default:
		return 0, a2a.NewError(a2a.ErrInternalError, "unsupported a2a event type "+fmt.Sprintf("%T", update.Event))
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}

	var newVersion int64
	err := store.WriteTx(ctx, s.db, func(tx *sql.Tx) error {
		var (
			v   int64
			err error
		)
		switch {
		case state != "":
			v, err = store.UpdateA2AStatusState(ctx, tx, id, state, at, int64(update.PrevVersion))
		case msgJSON != "":
			v, err = store.AppendA2AHistory(ctx, tx, id, msgJSON, int64(update.PrevVersion))
		default: // artifact event: ack with the current version, no change
			row, gerr := store.GetA2ATask(ctx, tx, id)
			if gerr != nil {
				return gerr
			}
			if row == nil {
				return a2a.ErrTaskNotFound
			}
			v = row.Version
		}
		if err != nil {
			return err
		}
		newVersion = v
		return nil
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrA2ATaskNotFound):
			return 0, a2a.ErrTaskNotFound
		case errors.Is(err, store.ErrA2AConcurrentModification):
			return 0, taskstore.ErrConcurrentModification
		}
		return 0, err
	}
	return taskstore.TaskVersion(newVersion), nil
}

// Get loads a task and self-heals its A2A-side state from the live board.
// When the board task still exists but the join row has drifted, the row is
// repaired (SetA2ATaskState, no OCC) and the healed state is returned. When
// the board task is gone the stored state stands (there is no board concept
// to re-derive from; the row is kept for audit).
func (s *Store) Get(ctx context.Context, taskID a2a.TaskID) (*taskstore.StoredTask, error) {
	row, err := store.GetA2ATask(ctx, s.db, string(taskID))
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, a2a.ErrTaskNotFound
	}
	if st, gone := s.deriveState(ctx, row); !gone && st != row.StatusState {
		if err := store.WriteTx(ctx, s.db, func(tx *sql.Tx) error {
			_, err := store.SetA2ATaskState(ctx, tx, row.A2AID, st, time.Now().UTC())
			return err
		}); err == nil {
			row.StatusState = st
		}
	}
	return &taskstore.StoredTask{
		Task:    rowToTask(row),
		Version: taskstore.TaskVersion(row.Version),
	}, nil
}

// List returns join rows as A2A tasks, newest-first, with a base64 page
// token. Rows are returned as stored (the Bridge keeps them current); Get
// is the self-healing read.
func (s *Store) List(ctx context.Context, req *a2a.ListTasksRequest) (*a2a.ListTasksResponse, error) {
	pageSize := req.PageSize
	if pageSize <= 0 {
		pageSize = 50
	}
	if pageSize > 100 {
		pageSize = 100
	}
	var (
		cursorStatusAt time.Time
		cursorID       string
	)
	if req.PageToken != "" {
		if err := decodePageToken(req.PageToken, &cursorStatusAt, &cursorID); err != nil {
			return nil, a2a.NewError(a2a.ErrInvalidParams, "invalid page token")
		}
	}
	f := store.A2AListFilter{
		ContextID:   req.ContextID,
		State:       string(req.Status),
		StatusAtAft: req.StatusTimestampAfter,
	}
	rows, err := store.A2ATaskList(ctx, s.db, f, pageSize+1, cursorStatusAt, cursorID)
	if err != nil {
		return nil, a2aErr(err)
	}
	total, err := store.A2ATaskCount(ctx, s.db, f)
	if err != nil {
		return nil, a2aErr(err)
	}
	hasNext := len(rows) > pageSize
	if hasNext {
		rows = rows[:pageSize]
	}
	tasks := make([]*a2a.Task, 0, len(rows))
	for _, r := range rows {
		tasks = append(tasks, rowToTask(r))
	}
	if req.HistoryLength != nil && *req.HistoryLength >= 0 {
		for _, t := range tasks {
			if len(t.History) > *req.HistoryLength {
				t.History = t.History[len(t.History)-*req.HistoryLength:]
			}
		}
	}
	resp := &a2a.ListTasksResponse{
		Tasks:     tasks,
		TotalSize: total,
		PageSize:  pageSize,
	}
	if hasNext {
		last := rows[len(rows)-1]
		resp.NextPageToken = encodePageToken(last.StatusAt, last.A2AID)
	}
	return resp, nil
}

// deriveState re-derives the A2A state of a join row from the live board.
// Returns (state, false) on success; ("", true) when the board or task no
// longer exists.
func (s *Store) deriveState(ctx context.Context, row *store.A2ATaskRow) (string, bool) {
	board, err := s.core.GetBoard(ctx, row.Board)
	if err != nil {
		return "", true
	}
	// A machine derivation read: anonymous (no watermark, LIA-681).
	ts, err := s.core.GetTask(ctx, row.Board, row.TaskKey, "")
	if err != nil {
		return "", true
	}
	return string(mapState(board.Workflow, ts.Task)), false
}

// rowToTask renders a join row as an A2A task (metadata carries the board
// link so both id spaces resolve from the A2A side).
func rowToTask(row *store.A2ATaskRow) *a2a.Task {
	ts := row.StatusAt
	return &a2a.Task{
		ID:        a2a.TaskID(row.A2AID),
		ContextID: row.ContextID,
		Status:    a2a.TaskStatus{State: a2a.TaskState(row.StatusState), Timestamp: &ts},
		Metadata:  map[string]any{metaBoard: row.Board, metaTaskKey: row.TaskKey},
		History:   decodeHistory(row.History),
	}
}

// decodeHistory turns stored raw-JSON history documents into A2A messages
// (undecodable entries, e.g. the "null" sentinel, are skipped). Legacy rows
// written before LIA-434 hold double-encoded entries (a JSON string
// containing the message): unwrap one level and decode, so stored reads do
// not lose them.
func decodeHistory(docs []string) []*a2a.Message {
	out := make([]*a2a.Message, 0, len(docs))
	for _, doc := range docs {
		var m a2a.Message
		if err := json.Unmarshal([]byte(doc), &m); err == nil {
			out = append(out, &m)
			continue
		}
		var legacy string
		if err := json.Unmarshal([]byte(doc), &legacy); err == nil {
			var lm a2a.Message
			if err := json.Unmarshal([]byte(legacy), &lm); err == nil {
				out = append(out, &lm)
			}
		}
	}
	return out
}

// boardLink extracts the board/task_key metadata pair.
func boardLink(meta map[string]any) (board, key string, ok bool) {
	b, bok := meta[metaBoard].(string)
	k, kok := meta[metaTaskKey].(string)
	return b, k, bok && kok && b != "" && k != ""
}

// pageToken is the opaque list cursor (base64 JSON): the (status_at, a2a_id)
// pair of the last row of the previous page.
type pageToken struct {
	At time.Time `json:"at"`
	ID string    `json:"id"`
}

func encodePageToken(at time.Time, id string) string {
	b, _ := json.Marshal(pageToken{At: at, ID: id})
	return base64.StdEncoding.EncodeToString(b)
}

func decodePageToken(s string, at *time.Time, id *string) error {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return err
	}
	var pt pageToken
	if err := json.Unmarshal(b, &pt); err != nil {
		return err
	}
	*at = pt.At
	*id = pt.ID
	return nil
}
