// SPDX-License-Identifier: AGPL-3.0-only

// board_retention_test.go — M13, LIA-338: the per-board event retention
// window at the engine. One test per acceptance: create validation
// (negative = BAD_REQUEST, 0 and positive accepted), the round trip
// through the board read, and the JSON shape (0 = omitted, byte-for-byte
// the pre-LIA-338 board document).
package logic

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// TestBoardRetentionCreateValidation — a negative window is refused at
// create (the engine never stores a value the pass cannot use); 0 and
// positive are accepted.
func TestBoardRetentionCreateValidation(t *testing.T) {
	e := newEnv(t, model.W1Default)
	_, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: "neg", Name: "neg", Prefix: "NEG",
		Workflow: model.W1Default, Retention: -1,
	}, "setup")
	if err == nil {
		t.Fatal("a negative retention must be refused at create")
	}
	ce, ok := model.As(err)
	if !ok || ce.Code != model.CodeBadRequest {
		t.Fatalf("negative window: want BAD_REQUEST, got: %v", err)
	}
	// 0 (inherit) and positive are accepted.
	if _, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: "zero", Name: "zero", Prefix: "Z",
		Workflow: model.W1Default, Retention: 0,
	}, "setup"); err != nil {
		t.Fatalf("retention 0 must be accepted: %v", err)
	}
}

// TestBoardRetentionRoundTrip — the window set at create comes back on
// the board read; a 0 window is omitted from the JSON (byte-for-byte the
// pre-LIA-338 shape).
func TestBoardRetentionRoundTrip(t *testing.T) {
	e := newEnv(t, model.W1Default)
	if _, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: "wide", Name: "wide", Prefix: "W",
		Workflow: model.W1Default, Retention: 3600,
	}, "setup"); err != nil {
		t.Fatalf("create wide: %v", err)
	}
	if _, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{
		Key: "plain", Name: "plain", Prefix: "P",
		Workflow: model.W1Default,
	}, "setup"); err != nil {
		t.Fatalf("create plain: %v", err)
	}

	wide, err := e.core.GetBoard(e.ctx(), "wide")
	if err != nil {
		t.Fatalf("get wide: %v", err)
	}
	if wide.Retention != 3600 {
		t.Fatalf("wide board must carry its window: got %d, want 3600", wide.Retention)
	}
	plain, err := e.core.GetBoard(e.ctx(), "plain")
	if err != nil {
		t.Fatalf("get plain: %v", err)
	}
	if plain.Retention != 0 {
		t.Fatalf("plain board must read 0 = inherit: got %d", plain.Retention)
	}

	// The JSON shape: the window carried when set, omitted when 0.
	wideJSON, err := json.Marshal(wide)
	if err != nil {
		t.Fatalf("marshal wide: %v", err)
	}
	if !strings.Contains(string(wideJSON), `"retention":3600`) {
		t.Fatalf("wide board JSON must carry the window: %s", wideJSON)
	}
	plainJSON, err := json.Marshal(plain)
	if err != nil {
		t.Fatalf("marshal plain: %v", err)
	}
	if strings.Contains(string(plainJSON), `"retention"`) {
		t.Fatalf("plain board JSON must omit retention (byte-for-byte the pre-LIA-338 shape): %s", plainJSON)
	}
}
