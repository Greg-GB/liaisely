// SPDX-License-Identifier: AGPL-3.0-only

//go:build !dispatch

// dispatch_tag_untagged_test.go — the untagged half of the dispatch
// verb's tag split: the default build (the serve/mcp front doors)
// compiles the stub, and the dispatch verb refuses with the build
// instruction — not a silent unknown-verb, which would hide the
// power mode. Black-box: it drives the binary TestMain built (the
// buildtag marker keeps it untagged here).
package cli_test

import (
	"strings"
	"testing"
)

func TestDispatchUntaggedRefusesWithBuildInstruction(t *testing.T) {
	// The stub is the stub: a plain dispatch and dispatch --help both
	// carry the one behavior the untagged build has for the verb — the
	// refusal naming the build (there is no flag set to help about).
	for _, args := range [][]string{{"dispatch"}, {"dispatch", "--help"}} {
		code, stdout, errOut := run(t, nil, args...)
		stderr := string(errOut)
		if code == 0 {
			t.Fatalf("%v: the untagged dispatch verb must refuse, not run\nstdout: %s", args, stdout)
		}
		if strings.Contains(stderr, `unknown command "dispatch"`) {
			t.Fatalf("%v: the refusal must be the tag split's, not a generic unknown-verb (the verb must be advertised)\nstderr: %s", args, stderr)
		}
		if !strings.Contains(stderr, "-tags dispatch") {
			t.Fatalf("%v: the refusal must name the build (-tags dispatch)\nstderr: %s", args, stderr)
		}
	}
}
