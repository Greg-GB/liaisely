// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// configdoc_dispatch_test.go — the dispatch half of the configuration-
// reference drift guard (the untagged half, configdoc_test.go, covers
// the serve flags and the workflow JSON fields; this file covers the
// dispatch registration, which lives in the tagged half of the CLI and
// is therefore checked by the tagged suite only).
package cli

import (
	"flag"
	"os"
	"testing"
)

func TestConfigDocDispatchSurfaces(t *testing.T) {
	b, err := os.ReadFile(configDocPath())
	if err != nil {
		t.Fatalf("read the configuration reference: %v", err)
	}
	doc := string(b)

	dispatchSet := flag.NewFlagSet("configdoc-dispatch", flag.ContinueOnError)
	addDispatchFlags(dispatchSet)
	addChannelFlags(dispatchSet)
	dispatchSet.VisitAll(func(f *flag.Flag) {
		if !docHasFlag(doc, f.Name) {
			t.Errorf("docs/configuration.md is missing the dispatch flag --%s — add the row; the drift guard exists to keep the reference complete", f.Name)
		}
	})
}
