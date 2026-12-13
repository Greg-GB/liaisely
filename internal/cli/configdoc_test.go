// SPDX-License-Identifier: AGPL-3.0-only

package cli

// configdoc_test.go — the configuration-reference drift guard
// (M13, LIA-372, docs/configuration.md). The reference doc must name
// every registered serve/dispatch flag and every workflow JSON field:
// the doc is written from the same registrations and struct the engine
// uses, and this test keeps it honest — a new surface without a doc row
// is red here, before it ships.

import (
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// configDocPath resolves the reference doc from this package's directory.
func configDocPath() string {
	return filepath.Join("..", "..", "docs", "configuration.md")
}

// docHasFlag reports whether doc carries the flag --name as a complete
// token: --name followed by a character that cannot extend a flag name
// (a backtick, space, pipe, or end of line — never '-', a letter, or a
// digit). The boundary is what keeps --hermes from matching the doc's
// --hermes-agent row.
func docHasFlag(doc, name string) bool {
	prefix := "--" + name
	for i := 0; ; {
		i = strings.Index(doc[i:], prefix)
		if i < 0 {
			return false
		}
		i += len(prefix)
		if i >= len(doc) {
			return true
		}
		c := doc[i]
		if c == '-' || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		return true
	}
}

// workflowJSONFields walks the Workflow struct — and every struct
// reached through a pointer, slice, or map field — collecting the json
// tag names: the board-layer configuration surface.
func workflowJSONFields(t *testing.T, st reflect.Type) []string {
	t.Helper()
	var out []string
	for i := 0; i < st.NumField(); i++ {
		f := st.Field(i)
		tag := f.Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		name := strings.SplitN(tag, ",", 2)[0]
		if name == "" {
			continue
		}
		out = append(out, name)
		ft := f.Type
		if ft.Kind() == reflect.Pointer || ft.Kind() == reflect.Slice || ft.Kind() == reflect.Map {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct {
			out = append(out, workflowJSONFields(t, ft)...)
		}
	}
	return out
}

// TestConfigDocSurfaces is the drift guard: every registered serve flag
// and every workflow JSON field must appear in docs/configuration.md.
// The dispatch flags' half of the guard is tagged (configdoc_dispatch_test.go,
// //go:build dispatch): the dispatch registration lives in the tagged
// half of the CLI, so it is checked by the tagged suite. Separate flag
// sets (the serve and dispatch sets share flag names: re-registering
// into one set would panic).
func TestConfigDocSurfaces(t *testing.T) {
	b, err := os.ReadFile(configDocPath())
	if err != nil {
		t.Fatalf("read the configuration reference: %v", err)
	}
	doc := string(b)

	missing := func(kind, name string) {
		t.Errorf("docs/configuration.md is missing the %s %q — add the row; the drift guard exists to keep the reference complete", kind, name)
	}

	serveSet := flag.NewFlagSet("configdoc-serve", flag.ContinueOnError)
	addServeFlags(serveSet)
	serveSet.VisitAll(func(f *flag.Flag) {
		if !docHasFlag(doc, f.Name) {
			missing("serve flag", "--"+f.Name)
		}
	})

	for _, name := range workflowJSONFields(t, reflect.TypeOf(model.Workflow{})) {
		// The reference carries workflow fields backticked (`ttl_min`);
		// the backtick boundary keeps a one-letter field name from
		// passing on a prose occurrence.
		if !strings.Contains(doc, "`"+name+"`") {
			missing("workflow JSON field", name)
		}
	}
}
