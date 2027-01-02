// SPDX-License-Identifier: AGPL-3.0-only

// prfacts.go — the pr_facts table access (M10, LIA-60,
// docs/github-integration.md §1).
//
// One fact per (board, task, pr ref): the observed state of a referenced
// PR plus the merged evidence, the last_reported stamp (staleness made
// visible, §5) and the failure class of a failed query (a class, never a
// secret). The store knows rows; the engine (internal/logic) owns the law
// — which reports are legal and which ones are transitions.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// PRFactRow is one pr_facts row.
type PRFactRow struct {
	Board        string
	TaskKey      string
	PRRef        string
	State        string // "" until the first state observation
	MergedAt     *time.Time
	MergeCommit  string
	LastReported time.Time
	ReportedBy   string
	ErrorClass   string
	// ReviewVerdict / ReviewNote — the reviewer agent's judgment beside
	// the state (M11, LIA-128, docs/github-integration.md §8):
	// pass|fail, '' while unreported, with the note reference to the
	// findings. The state columns stay GitHub's observation; the verdict
	// is the reviewer's — the two never touch each other.
	ReviewVerdict string
	ReviewNote    string
	// CheckName / CheckConclusion — the poller's observation of the bar
	// check run beside the state (docs/github-integration.md, LIA-468): the
	// run's name plus its gate-relevant conclusion (pending|success|
	// failed), '' in both while unobserved (a run absent from the head is
	// no observation). Orthogonal to the other halves — they never touch
	// it, and it never touches them.
	CheckName       string
	CheckConclusion string
	// The late-hold observation half (M14, LIA-613): the no-auto
	// label's appearance after the first green sweep. NoAutoPRLabel /
	// NoAutoRowLabel are the two faces as the poller observed them at
	// the last state observation of an open PR (current-value halves —
	// the poller applies its configured label name; the engine never
	// learns it). FirstGreenAt is the first bar-check success
	// observation (sticky); LabelAtFirstGreen is the face snapshot
	// beside it; LateHoldAt is the appearance episode, stamped once.
	NoAutoPRLabel     bool
	NoAutoRowLabel    bool
	FirstGreenAt      *time.Time
	LabelAtFirstGreen bool
	LateHoldAt        *time.Time
	// The diff observation half (R2, LIA-725): the PR's changed-file
	// list, diff size, and the distinct commit authors, as the board
	// observed them (the poller's files/PR read). The routing reads
	// these facts; empty/zero = unobserved (the diff-touching
	// conditions do not fire on an unobserved half). HeadSHA is the
	// change guard: the head commit at the last diff read (the poller
	// re-reads only when it moves).
	FilesJSON   string
	DiffFiles   int
	DiffLines   int
	AuthorsJSON string
	HeadSHA     string
	// Repo is the observed forge's repo identity (layer 2 of the forge
	// law — pi's note 2): the Gitea observation path stamps the
	// Gitea repo (the owner/repo path) so the fact stays distinguishable from
	// a same-numbered GitHub fact. '' = unrecorded (the GitHub
	// observations, every historical row — byte-for-byte). The engine
	// preserves the stamp across every report that is not a Gitea state
	// observation (the orthogonality law).
	Repo string
	// RequestedReviewersJSON is the last observed requested-reviewer
	// set on an open PR (the forge-side review request: a
	// JSON array of the forge logins, '' = never observed (every
	// historical row — byte-for-byte); an empty array = observed, no
	// reviewers requested. The transition-dedupe anchor for the
	// reviewer wake: the engine diffs the observed set against the
	// stored one and wakes each newly added registered board agent
	// once. Only an OPEN state observation of the poller path moves
	// it; every other observation preserves it (the orthogonality law).
	RequestedReviewersJSON string
}

// prFactSelect is the shared column list (order = PRFactRow field order).
const prFactSelect = `board, task_key, pr_ref, state, merged_at, merge_commit, last_reported, reported_by, error_class, review_verdict, review_note, check_name, check_conclusion, no_auto_pr_label, no_auto_row_label, first_green_at, label_at_first_green, late_hold_at, files_json, diff_files, diff_lines, authors_json, head_sha, repo, requested_reviewers_json`

func scanPRFactRow(board, taskKey, prRef, state string, mergedAt sql.NullString,
	mergeCommit, lastReported, reportedBy, errorClass, reviewVerdict, reviewNote,
	checkName, checkConclusion string, noAutoPRLabel, noAutoRowLabel sql.NullInt64,
	firstGreenAt sql.NullString, labelAtFirstGreen sql.NullInt64, lateHoldAt sql.NullString,
	filesJSON, authorsJSON, headSHA, repo, requestedReviewersJSON string, diffFiles, diffLines sql.NullInt64) (*PRFactRow, error) {
	t, err := parseText(lastReported)
	if err != nil {
		return nil, fmt.Errorf("pr_facts last_reported: %w", err)
	}
	return &PRFactRow{
		Board: board, TaskKey: taskKey, PRRef: prRef, State: state,
		MergedAt: nullTime(mergedAt), MergeCommit: mergeCommit,
		LastReported: t, ReportedBy: reportedBy, ErrorClass: errorClass,
		ReviewVerdict: reviewVerdict, ReviewNote: reviewNote,
		CheckName: checkName, CheckConclusion: checkConclusion,
		NoAutoPRLabel: boolFromNull(noAutoPRLabel), NoAutoRowLabel: boolFromNull(noAutoRowLabel),
		FirstGreenAt: nullTime(firstGreenAt), LabelAtFirstGreen: boolFromNull(labelAtFirstGreen),
		LateHoldAt: nullTime(lateHoldAt),
		FilesJSON:  filesJSON, DiffFiles: int(diffFiles.Int64),
		DiffLines: int(diffLines.Int64), AuthorsJSON: authorsJSON, HeadSHA: headSHA,
		Repo: repo, RequestedReviewersJSON: requestedReviewersJSON,
	}, nil
}

// PRArtifactRef is one task-to-PR identity: a task's kind="pr" artifact
// (board, task key, PR ref) — the board-side poller's sweep unit
// (M10 Phase 2, docs/github-integration.md §2).
type PRArtifactRef struct {
	Board string
	Task  string
	PR    string
	// URL is the artifact's url field: the repo identity the PR lives
	// in when the URL names one (the cross-repo observation law —
	// the poller queries the URL's repo, not blindly the configured
	// one). "" when the artifact carries no URL.
	URL string
	// BoardRepo is the board's github_repo binding (LIA-1034): the repo
	// the board's URL-less artifacts are observed against. "" = unset —
	// the deployment's configured repo answers (the single-repo
	// construction, byte-for-byte). Carried by this read (the join to
	// boards) so the resolution law (URL > board > configured) is a
	// pure function of the ref, live per observation.
	BoardRepo string
}

// ListPRArtifactRefs returns every kind="pr" artifact on every board —
// the board-side poller's sweep list (M10 Phase 2). Boards and
// PR-carrying tasks are few by design, so the scan decodes the artifact
// JSON in Go: the column's shape stays the writer's concern, and a
// LIKE on a JSON blob would couple the poller to the encoding.
func ListPRArtifactRefs(ctx context.Context, db Queryer) ([]PRArtifactRef, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT t.board, t.key, t.artifacts_json, b.github_repo
		 FROM tasks t JOIN boards b ON b.key = t.board
		 ORDER BY t.board, t.key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PRArtifactRef
	for rows.Next() {
		var board, key, artifacts, boardRepo string
		if err := rows.Scan(&board, &key, &artifacts, &boardRepo); err != nil {
			return nil, err
		}
		arts, err := decodeJSONArtifacts(artifacts)
		if err != nil {
			return nil, fmt.Errorf("task %s/%s artifacts: %w", board, key, err)
		}
		for _, a := range arts {
			if a.Kind == "pr" {
				out = append(out, PRArtifactRef{Board: board, Task: key, PR: a.Ref, URL: a.URL, BoardRepo: boardRepo})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// PRFactState is one pr_facts row's identity plus its observed state —
// the poller's terminal-stickiness read (M13, LIA-540): one row per
// (board, task, pr_ref), the upsert making state the latest observed.
type PRFactState struct {
	Board   string
	TaskKey string
	PRRef   string
	State   string
}

// ListPRFactStates returns every fact row's identity + state in
// deterministic order (M13, LIA-540) — the join the sweep, the event
// tail and the comment sweep use to skip the terminal refs (a merged
// PR does not un-merge; a closed PR's state is settled).
func ListPRFactStates(ctx context.Context, q Queryer) ([]PRFactState, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT board, task_key, pr_ref, state FROM pr_facts ORDER BY board, task_key, pr_ref`)
	if err != nil {
		return nil, fmt.Errorf("list pr fact states: %w", err)
	}
	defer rows.Close()
	var out []PRFactState
	for rows.Next() {
		var s PRFactState
		if err := rows.Scan(&s.Board, &s.TaskKey, &s.PRRef, &s.State); err != nil {
			return nil, fmt.Errorf("scan pr fact state: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// GetPRFact returns one fact (nil, nil when absent).
func GetPRFact(ctx context.Context, q Queryer, board, taskKey, prRef string) (*PRFactRow, error) {
	var (
		boardCol, taskKeyCol, prRefCol, stateCol string
		mergedAt                                 sql.NullString
		mergeCommit, lastReported, reportedBy, errCls,
		verdict, note, checkName, checkConclusion string
		noAutoPRLabel, noAutoRowLabel, labelAtFirstGreen              sql.NullInt64
		firstGreenAt, lateHoldAt                                      sql.NullString
		filesJSON, authorsJSON, headSHA, repo, requestedReviewersJSON string
		diffFiles, diffLines                                          sql.NullInt64
	)
	err := q.QueryRowContext(ctx,
		`SELECT `+prFactSelect+` FROM pr_facts WHERE board = ? AND task_key = ? AND pr_ref = ?`,
		board, taskKey, prRef).Scan(&boardCol, &taskKeyCol, &prRefCol, &stateCol, &mergedAt,
		&mergeCommit, &lastReported, &reportedBy, &errCls, &verdict, &note,
		&checkName, &checkConclusion,
		&noAutoPRLabel, &noAutoRowLabel, &firstGreenAt, &labelAtFirstGreen, &lateHoldAt,
		&filesJSON, &diffFiles, &diffLines, &authorsJSON, &headSHA, &repo, &requestedReviewersJSON)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get pr fact: %s: %w", prRef, err)
	}
	return scanPRFactRow(boardCol, taskKeyCol, prRefCol, stateCol, mergedAt,
		mergeCommit, lastReported, reportedBy, errCls, verdict, note,
		checkName, checkConclusion, noAutoPRLabel, noAutoRowLabel,
		firstGreenAt, labelAtFirstGreen, lateHoldAt,
		filesJSON, authorsJSON, headSHA, repo, requestedReviewersJSON, diffFiles, diffLines)
}

// ListPRFacts returns a task's facts, by PR ref (deterministic order).
func ListPRFacts(ctx context.Context, q Queryer, board, taskKey string) ([]*PRFactRow, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT `+prFactSelect+` FROM pr_facts WHERE board = ? AND task_key = ? ORDER BY pr_ref`,
		board, taskKey)
	if err != nil {
		return nil, fmt.Errorf("list pr facts: %w", err)
	}
	defer rows.Close()
	var out []*PRFactRow
	for rows.Next() {
		var (
			boardCol, taskKeyCol, prRefCol, stateCol string
			mergedAt                                 sql.NullString
			mergeCommit, lastReported, reportedBy, errCls,
			verdict, note, checkName, checkConclusion string
			noAutoPRLabel, noAutoRowLabel, labelAtFirstGreen              sql.NullInt64
			firstGreenAt, lateHoldAt                                      sql.NullString
			filesJSON, authorsJSON, headSHA, repo, requestedReviewersJSON string
			diffFiles, diffLines                                          sql.NullInt64
		)
		if err := rows.Scan(&boardCol, &taskKeyCol, &prRefCol, &stateCol, &mergedAt,
			&mergeCommit, &lastReported, &reportedBy, &errCls, &verdict, &note,
			&checkName, &checkConclusion,
			&noAutoPRLabel, &noAutoRowLabel, &firstGreenAt, &labelAtFirstGreen, &lateHoldAt,
			&filesJSON, &diffFiles, &diffLines, &authorsJSON, &headSHA, &repo, &requestedReviewersJSON); err != nil {
			return nil, fmt.Errorf("scan pr fact: %w", err)
		}
		r, err := scanPRFactRow(boardCol, taskKeyCol, prRefCol, stateCol, mergedAt,
			mergeCommit, lastReported, reportedBy, errCls, verdict, note,
			checkName, checkConclusion, noAutoPRLabel, noAutoRowLabel,
			firstGreenAt, labelAtFirstGreen, lateHoldAt,
			filesJSON, authorsJSON, headSHA, repo, requestedReviewersJSON, diffFiles, diffLines)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListPRFactsForBoard returns every fact on one board, by task key then PR
// ref (deterministic order) — the board page's read of the review-verdict
// mark beside the row (M11, LIA-128): the page fetches the board's facts
// once and joins them to the task list client-side.
func ListPRFactsForBoard(ctx context.Context, q Queryer, board string) ([]*PRFactRow, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT `+prFactSelect+` FROM pr_facts WHERE board = ? ORDER BY task_key, pr_ref`,
		board)
	if err != nil {
		return nil, fmt.Errorf("list board pr facts: %w", err)
	}
	defer rows.Close()
	var out []*PRFactRow
	for rows.Next() {
		var (
			boardCol, taskKeyCol, prRefCol, stateCol string
			mergedAt                                 sql.NullString
			mergeCommit, lastReported, reportedBy, errCls,
			verdict, note, checkName, checkConclusion string
			noAutoPRLabel, noAutoRowLabel, labelAtFirstGreen              sql.NullInt64
			firstGreenAt, lateHoldAt                                      sql.NullString
			filesJSON, authorsJSON, headSHA, repo, requestedReviewersJSON string
			diffFiles, diffLines                                          sql.NullInt64
		)
		if err := rows.Scan(&boardCol, &taskKeyCol, &prRefCol, &stateCol, &mergedAt,
			&mergeCommit, &lastReported, &reportedBy, &errCls, &verdict, &note,
			&checkName, &checkConclusion,
			&noAutoPRLabel, &noAutoRowLabel, &firstGreenAt, &labelAtFirstGreen, &lateHoldAt,
			&filesJSON, &diffFiles, &diffLines, &authorsJSON, &headSHA, &repo, &requestedReviewersJSON); err != nil {
			return nil, fmt.Errorf("scan pr fact: %w", err)
		}
		r, err := scanPRFactRow(boardCol, taskKeyCol, prRefCol, stateCol, mergedAt,
			mergeCommit, lastReported, reportedBy, errCls, verdict, note,
			checkName, checkConclusion, noAutoPRLabel, noAutoRowLabel,
			firstGreenAt, labelAtFirstGreen, lateHoldAt,
			filesJSON, authorsJSON, headSHA, repo, requestedReviewersJSON, diffFiles, diffLines)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// UpsertPRFactTx inserts or updates one fact row inside the caller's
// transaction (the single-writer ordering makes read-modify-write safe).
func UpsertPRFactTx(ctx context.Context, tx *sql.Tx, r *PRFactRow) error {
	var mergedAt any
	if r.MergedAt != nil {
		mergedAt = nowText(*r.MergedAt)
	}
	var firstGreenAt any
	if r.FirstGreenAt != nil {
		firstGreenAt = nowText(*r.FirstGreenAt)
	}
	var lateHoldAt any
	if r.LateHoldAt != nil {
		lateHoldAt = nowText(*r.LateHoldAt)
	}
	boolInt := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO pr_facts (board, task_key, pr_ref, state, merged_at, merge_commit, last_reported, reported_by, error_class, review_verdict, review_note, check_name, check_conclusion, no_auto_pr_label, no_auto_row_label, first_green_at, label_at_first_green, late_hold_at, files_json, diff_files, diff_lines, authors_json, head_sha, repo, requested_reviewers_json)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(board, task_key, pr_ref) DO UPDATE SET
		   state = excluded.state,
		   merged_at = excluded.merged_at,
		   merge_commit = excluded.merge_commit,
		   last_reported = excluded.last_reported,
		   reported_by = excluded.reported_by,
		   error_class = excluded.error_class,
		   review_verdict = excluded.review_verdict,
		   review_note = excluded.review_note,
		   check_name = excluded.check_name,
		   check_conclusion = excluded.check_conclusion,
		   no_auto_pr_label = excluded.no_auto_pr_label,
		   no_auto_row_label = excluded.no_auto_row_label,
		   first_green_at = excluded.first_green_at,
		   label_at_first_green = excluded.label_at_first_green,
		   late_hold_at = excluded.late_hold_at,
		   files_json = excluded.files_json,
		   diff_files = excluded.diff_files,
		   diff_lines = excluded.diff_lines,
		   authors_json = excluded.authors_json,
		   head_sha = excluded.head_sha,
		   repo = excluded.repo,
		   requested_reviewers_json = excluded.requested_reviewers_json`,
		r.Board, r.TaskKey, r.PRRef, r.State, mergedAt, r.MergeCommit,
		nowText(r.LastReported), r.ReportedBy, r.ErrorClass,
		r.ReviewVerdict, r.ReviewNote, r.CheckName, r.CheckConclusion,
		boolInt(r.NoAutoPRLabel), boolInt(r.NoAutoRowLabel),
		firstGreenAt, boolInt(r.LabelAtFirstGreen), lateHoldAt,
		r.FilesJSON, int64(r.DiffFiles), int64(r.DiffLines), r.AuthorsJSON, r.HeadSHA,
		r.Repo, r.RequestedReviewersJSON)
	if err != nil {
		return fmt.Errorf("upsert pr fact: %s: %w", r.PRRef, err)
	}
	return nil
}

// DeletePRFacts removes all of a task's facts (the DeleteTask/
// DeleteBoard cascade: facts are a task's rows and die with it).
func DeletePRFacts(ctx context.Context, tx *sql.Tx, board, taskKey string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM pr_facts WHERE board = ? AND task_key = ?`, board, taskKey)
	if err != nil {
		return fmt.Errorf("delete pr facts: %w", err)
	}
	return nil
}
