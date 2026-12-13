// SPDX-License-Identifier: AGPL-3.0-only

// board_inputcap_test.go — M13, LIA-339: the per-board free-text byte
// cap. The board's value (set at create) replaces the LIA-318 global
// default at the mutation boundary; 0/absent = inherit (byte-for-byte
// today). One test per acceptance: the two-board accept/refuse, the
// inherit board, the create validation, the note entry, and the round
// trip through the board read.
package logic

import (
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// oneMB is the acceptance's per-board cap: comfortably over the 64KB
// default, well under any sane payload.
const oneMB = 1024 * 1024

// bigInput is the acceptance's 700KB payload: over the default, under
// the 1MB cap.
var bigInput = strings.Repeat("x", 700*1024)

// addCapBoard creates a second board on the same core with the given
// cap, returns its key.
func addCapBoard(t *testing.T, e *env, key string, cap int64) string {
	t.Helper()
	if _, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: key, Name: key, Prefix: strings.ToUpper(key),
		Workflow: model.W1Default, InputCap: cap,
	}, "setup"); err != nil {
		t.Fatalf("create board %s: %v", key, err)
	}
	return key
}

// addCapTask creates one task on the named board, returns its key.
func (e *env) addCapTask(t *testing.T, board, title string) string {
	t.Helper()
	task, err := e.core.CreateTask(e.ctx(), board, model.TaskSpec{Title: title}, "setup")
	if err != nil {
		t.Fatalf("create task on %s: %v", board, err)
	}
	return task.Key
}

// TestBoardInputCapComment — the acceptance: a board with a 1MB cap
// accepts a 700KB comment that the default board refuses (the LIA-318
// key); the 65536-byte boundary is accepted on both.
func TestBoardInputCapComment(t *testing.T) {
	e := newEnv(t, model.W1Default)
	cap := addCapBoard(t, e, "cap", oneMB)

	defKey := e.add(t, "default comment", nil).Key
	capKey := e.addCapTask(t, cap, "capped comment")

	// The default board refuses the 700KB body with the LIA-318 key...
	_, err := e.core.AddComment(e.ctx(), e.board, defKey, bigInput, "", "a")
	wantCap(t, "default comment", "comment body", err)
	// ...and the capped board accepts it.
	if _, err := e.core.AddComment(e.ctx(), cap, capKey, bigInput, "", "a"); err != nil {
		t.Fatalf("1MB board must accept the 700KB comment: %v", err)
	}
	// The 65536-byte boundary: accepted on both (the default board is
	// byte-for-byte LIA-318).
	if _, err := e.core.AddComment(e.ctx(), e.board, defKey, atInput, "", "a"); err != nil {
		t.Fatalf("default board must accept the cap-sized body: %v", err)
	}
	if _, err := e.core.AddComment(e.ctx(), cap, capKey, atInput, "", "a"); err != nil {
		t.Fatalf("capped board must accept the cap-sized body: %v", err)
	}
}

// TestBoardInputCapInherit — a board created with cap 0 behaves exactly
// as LIA-318's default (the 0 = inherit acceptance).
func TestBoardInputCapInherit(t *testing.T) {
	e := newEnv(t, model.W1Default)
	inherit := addCapBoard(t, e, "inh", 0)
	key := e.addCapTask(t, inherit, "inherit comment")

	_, err := e.core.AddComment(e.ctx(), inherit, key, overInput, "", "a")
	wantCap(t, "inherit comment", "comment body", err)
	if _, err := e.core.AddComment(e.ctx(), inherit, key, atInput, "", "a"); err != nil {
		t.Fatalf("inherit board must accept the cap-sized body: %v", err)
	}
}

// TestBoardInputCapCreateValidation — a negative cap is refused at
// create (the engine never stores a value the bound check cannot use);
// 0 and positive are accepted.
func TestBoardInputCapCreateValidation(t *testing.T) {
	e := newEnv(t, model.W1Default)
	_, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: "neg", Name: "neg", Prefix: "NEG",
		Workflow: model.W1Default, InputCap: -1,
	}, "setup")
	if err == nil {
		t.Fatal("a negative input_cap must be refused at create")
	}
	if ce, ok := model.As(err); !ok || ce.Code != model.CodeBadRequest {
		t.Fatalf("negative cap: want BAD_REQUEST, got: %v", err)
	}
	addCapBoard(t, e, "zero", 0)
	addCapBoard(t, e, "pos", oneMB)
}
