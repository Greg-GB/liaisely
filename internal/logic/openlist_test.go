// SPDX-License-Identifier: AGPL-3.0-only

// openlist_test.go — the open-only list-read default (LIA-1270): the
// terminal-row exclusion. The end-role statuses are resolved from the
// board's workflow (terminalStatuses), pushed into the query as
// StatusNotIn, and the faces opt out with an explicit all-rows flag.
// The internal rollup reads (digest, report, briefing, metrics, the
// dispatcher) never set OpenOnly — they need the terminal rows — so
// this file pins BOTH directions of the default.

package logic

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

func hasTaskKey(items []model.Task, key string) bool {
	for _, it := range items {
		if it.Key == key {
			return true
		}
	}
	return false
}

// makeTerminal walks a task to a cancelled (end-role) row: the only
// route the move gate allows is backlog -> ready -> claim -> end.
func makeTerminal(t *testing.T, e *env, title string) string {
	t.Helper()
	key := e.add(t, title, nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "bob")
	e.move(t, key, "cancelled", "no longer needed", "bob")
	return key
}

// TestListTasksOpenOnly pins both directions of the LIA-1270 default on
// the per-board list face: the all-rows read (the opt-out, and the law
// the internal rollup reads rely on) includes the terminal row; the
// open-only read excludes it and keeps the open rows.
func TestListTasksOpenOnly(t *testing.T) {
	e := newEnv(t, model.W1Default)
	openA := e.add(t, "open-a", nil).Key
	openB := e.add(t, "open-b", nil).Key
	term := makeTerminal(t, e, "terminal")

	all, err := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{}, 50, 0)
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if !hasTaskKey(all.Items, term) {
		t.Errorf("all-rows read is missing the terminal row %s", term)
	}
	if len(all.Items) != 3 {
		t.Errorf("all-rows read = %d rows, want 3", len(all.Items))
	}

	open, err := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{OpenOnly: true}, 50, 0)
	if err != nil {
		t.Fatalf("list open-only: %v", err)
	}
	if hasTaskKey(open.Items, term) {
		t.Errorf("open-only read included the terminal row %s", term)
	}
	if !hasTaskKey(open.Items, openA) || !hasTaskKey(open.Items, openB) {
		t.Errorf("open-only read dropped an open row")
	}
	if len(open.Items) != 2 {
		t.Errorf("open-only read = %d rows, want 2", len(open.Items))
	}
}

// TestListTasksOpenOnlyStatusFilter pins that the exclusion composes with
// an explicit status filter (the SQL ANDs both): a status filter that
// names an open status still works under OpenOnly, and the exclusion
// never resurrects a terminal row.
func TestListTasksOpenOnlyStatusFilter(t *testing.T) {
	e := newEnv(t, model.W1Default)
	openA := e.add(t, "open-a", nil).Key
	e.move(t, openA, "ready", "", "setup")
	makeTerminal(t, e, "terminal")

	open, err := e.core.ListTasks(e.ctx(), e.board, model.TaskFilter{OpenOnly: true, Status: "ready"}, 50, 0)
	if err != nil {
		t.Fatalf("list open-only+status: %v", err)
	}
	for _, it := range open.Items {
		if it.Status == "cancelled" || it.Status == "done" {
			t.Errorf("open-only+status read included terminal row %s (%s)", it.Key, it.Status)
		}
	}
}

// TestTerminalStatuses pins the resolution: the end-role set is the
// workflow's own (done + cancelled in W1Default), not a hardcoded pair.
func TestTerminalStatuses(t *testing.T) {
	e := newEnv(t, model.W1Default)
	got, err := e.core.terminalStatuses(e.ctx(), e.board)
	if err != nil {
		t.Fatalf("terminalStatuses: %v", err)
	}
	want := map[string]bool{"done": true, "cancelled": true}
	if len(got) != len(want) {
		t.Fatalf("terminalStatuses = %v, want the end-role keys %v", got, want)
	}
	for _, k := range got {
		if !want[k] {
			t.Errorf("terminalStatuses includes non-end status %q", k)
		}
	}
}
