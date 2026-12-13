// SPDX-License-Identifier: AGPL-3.0-only

package cli_test

import (
	"strings"
	"testing"
)

// TestUnknownCommandSuggestsClosest (LIA-704): a one-keyboard-error miss
// points at the right form — 'task done' suggests the top-level done
// verb, '--description' suggests --desc, and a truly unknown input keeps
// the bare fallback.
func TestUnknownCommandSuggestsClosest(t *testing.T) {
	// 'task done' — done is a top-level verb, not a task subcommand.
	code, _, stderr := run(t, nil, "task", "done")
	if code != 1 {
		t.Fatalf("task done exit: %d", code)
	}
	if !strings.Contains(string(stderr), `unknown subcommand "done"`) ||
		!strings.Contains(string(stderr), `the top-level verb "done"`) {
		t.Fatalf("task done: no top-level-verb suggestion in stderr:\n%s", stderr)
	}

	// 'task add --description' — the flag suggestion lands after the
	// flag package's bare line and usage block.
	code, _, stderr = run(t, nil, "task", "add", "--description", "x")
	if code != 1 {
		t.Fatalf("task add --description exit: %d", code)
	}
	if !strings.Contains(string(stderr), "flag provided but not defined: -description") ||
		!strings.Contains(string(stderr), "(did you mean --desc?)") {
		t.Fatalf("task add --description: no flag suggestion in stderr:\n%s", stderr)
	}

	// 'task frobnicate' — nothing close: the bare fallback, no
	// suggestion line.
	code, _, stderr = run(t, nil, "task", "frobnicate")
	if code != 1 {
		t.Fatalf("task frobnicate exit: %d", code)
	}
	if !strings.Contains(string(stderr), `unknown subcommand "frobnicate"`) ||
		strings.Contains(string(stderr), "did you mean") {
		t.Fatalf("task frobnicate: expected the bare fallback:\n%s", stderr)
	}
}
