// SPDX-License-Identifier: AGPL-3.0-only

// workflow_edit_test.go — end-to-end acceptance of the board
// configuration editor (M13, LIA-390): the six-field workflow override
// (the claim ttl and cap, the three attention thresholds, the review
// gate) round-trips through the real server, and the caller-class law
// of the route is pinned — the engine refuses the agent class on this
// route only for the gate field and the auto_merge proof
// (TestSetWorkflowGateCallerClass); the six fields the page's form
// offers are writable by any authenticated caller, the law the page's
// offer-and-refuse design stands on.
package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// editWorkflow is W1Default with the form's six fields set: the claim
// ttl/cap, the three attention thresholds, and the review gate.
func editWorkflow(ttlMin, maxHeld, activeMin, blockedMin, reviewMin int, gatedBy string) model.Workflow {
	wf := model.W1Default
	wf.Statuses = append([]model.Status(nil), wf.Statuses...)
	wf.Claim = model.ClaimConf{From: "ready", To: "in_progress", TTLMin: ttlMin, MaxHeld: maxHeld}
	wf.Review = model.ReviewConf{GatedBy: gatedBy}
	wf.Attention = model.AttentionConf{
		ActiveStaleMin:  activeMin,
		BlockedStaleMin: blockedMin,
		ReviewStaleMin:  reviewMin,
	}
	return wf
}

// readItBoard GETs the board and decodes it, failing the test on error.
func readItBoard(t *testing.T, e *itEnv, key string, headers map[string]string) model.Board {
	t.Helper()
	st, db := e.do(t, "GET", "/api/v1/boards/"+key, headers, nil)
	if st != http.StatusOK {
		t.Fatalf("board read: %d %s", st, db)
	}
	var b model.Board
	if err := json.Unmarshal(db, &b); err != nil {
		t.Fatalf("board body: %v", err)
	}
	return b
}

// Operator class (the shared token): the six-field edit lands, and the
// board re-read shows the new values (the acceptance pin: success
// re-reads, the values are there).
func TestWorkflowEditOperatorClass(t *testing.T) {
	e := newItEnv(t)
	const bk = "wfe"
	makeGateBoard(t, e, bk)

	status, data := putWorkflow(t, e, bk, editWorkflow(45, 3, 120, 90, 60, "reviewer"), itHeaders("op"))
	if status != http.StatusOK {
		t.Fatalf("operator six-field edit: %d %s", status, data)
	}
	got := readItBoard(t, e, bk, itHeaders("op"))
	c := got.Workflow.Claim
	if c.TTLMin != 45 || c.MaxHeld != 3 {
		t.Fatalf("claim not updated: %+v", c)
	}
	a := got.Workflow.Attention
	if a.ActiveStaleMin != 120 || a.BlockedStaleMin != 90 || a.ReviewStaleMin != 60 {
		t.Fatalf("attention not updated: %+v", a)
	}
	if got.Workflow.Review.GatedBy != "reviewer" {
		t.Fatalf("review gate not updated: %+v", got.Workflow.Review)
	}
}

// Agent class (a personal token): the SAME six fields are not refused —
// the route's caller-class law covers only the gate field and the
// auto_merge proof (TestSetWorkflowGateCallerClass). The page offers
// the form to every viewer and renders any refusal verbatim; this pin
// is the law that makes that safe (the agent's edit lands, re-read).
func TestWorkflowEditAgentClass(t *testing.T) {
	e := newItEnv(t)
	const bk = "wfe2"
	makeGateBoard(t, e, bk)

	agentTok := issueToken(t, e, "worker")
	agentHdr := map[string]string{"Authorization": "Bearer " + agentTok, "X-Agent": "worker"}
	status, data := putWorkflow(t, e, bk, editWorkflow(45, 3, 120, 90, 60, "reviewer"), agentHdr)
	if status != http.StatusOK {
		t.Fatalf("agent six-field edit must not be refused: %d %s", status, data)
	}
	got := readItBoard(t, e, bk, agentHdr)
	if got.Workflow.Claim.TTLMin != 45 || got.Workflow.Review.GatedBy != "reviewer" {
		t.Fatalf("agent edit did not land: claim=%+v review=%+v", got.Workflow.Claim, got.Workflow.Review)
	}
}
