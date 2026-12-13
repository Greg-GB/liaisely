// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// dispatch_tag_test.go — the tagged half of the dispatch verb's tag
// split: with the tag, the verb is the real command (it reaches the
// flag validation, not the untagged stub's refusal). Black-box: it
// drives the binary TestMain built (the buildtag marker keeps it
// tagged here).
package cli_test

import (
	"strings"
	"testing"
)

func TestDispatchTaggedVerbIsPresent(t *testing.T) {
	code, _, errOut := run(t, nil, "dispatch")
	stderr := string(errOut)
	if code == 0 {
		t.Fatalf("dispatch without --url/--board must fail validation, not run\nstderr: %s", stderr)
	}
	if strings.Contains(stderr, "not built into this binary") {
		t.Fatalf("the tagged binary must not carry the untagged refusal\nstderr: %s", stderr)
	}
	if !strings.Contains(stderr, "requires a board server") {
		t.Fatalf("the tagged dispatch verb must reach the flag validation (it got a different refusal)\nstderr: %s", stderr)
	}
}

// TestDispatchTaggedHelpIsALookup — the tagged dispatch obeys the repo's
// help law: --help prints the flag set's usage, exits 0, and runs
// nothing (the parseInterleaved ErrHelp fix, pinned for this verb).
func TestDispatchTaggedHelpIsALookup(t *testing.T) {
	code, stdout, errOut := run(t, nil, "dispatch", "--help")
	stderr := string(errOut)
	if code != 0 {
		t.Fatalf("dispatch --help: exit %d, want 0\nstderr: %s", code, stderr)
	}
	if len(stdout) != 0 {
		t.Fatalf("dispatch --help: stdout must be empty, got %s", stdout)
	}
	if !strings.Contains(stderr, "Usage of") {
		t.Fatalf("dispatch --help: stderr must carry the flag set's usage\nstderr: %s", stderr)
	}
}
