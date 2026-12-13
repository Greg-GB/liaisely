// SPDX-License-Identifier: AGPL-3.0-only

// openapi_prose_test.go — the served-contract prose-hygiene pin.
//
// openapi.json is the machine-readable contract clients consume, and the
// repo is public: the human-readable prose (every `description` and `summary`
// string) must carry no internal references — no task keys (LIA-<n>), no
// milestone or plan-item pointers (M<n>, E/G/R/P/I/D<n>), no doc-section
// marks (the § symbol), no internal dates. This test walks every
// description/summary value in the served spec and fails on any of them, so a
// re-introduced internal ref is a red at the source, not a leak at the edge.
//
// It is the machine-verified half of the "no internal refs in the served
// contract" acceptance. I10 (openapi_test.go) pins the structural contract
// (paths, schemas, params, status codes); this pins the prose. The two are
// complementary: I10 never reads description text, and this never touches
// structure.
package api_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// internalRef is one class of internal reference that must not appear in the
// served contract's prose. The patterns are RE2 (Go's regexp has no
// lookbehind), so word boundaries do the guarding: \bM\d+ never reads the
// "M25" inside "BM25" (a ranking algorithm) as a milestone, because there is
// no word boundary between the B and the M.
type internalRef struct {
	name   string
	re     *regexp.Regexp
	sample string // a string re MUST match (self-check: a dead pattern is a red)
}

var internalRefs = []internalRef{
	{"task key LIA-<n>", regexp.MustCompile(`LIA-\d+`), "see LIA-12"},
	{"doc-section mark §", regexp.MustCompile(`§`), "plan §18.3"},
	{"milestone M<n>", regexp.MustCompile(`\bM\d+`), "M13 work"},
	{"plan-item E/G/R/P/I/D<n>", regexp.MustCompile(`\b[EGPRID]\d+\b`), "the E3 item"},
	// No trailing boundary: an internal date may be a bare date or a
	// datetime (2026-11-10T09:30:00Z); the leading \b keeps it off longer
	// digit runs.
	{"internal date", regexp.MustCompile(`\b20\d{2}-\d{2}-\d{2}`), "since 2026-11-10"},
}

// collectProse walks a decoded JSON value and appends every string bound to a
// `description` or `summary` key, at any depth, to acc.
func collectProse(v any, acc *[]string) {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if k == "description" || k == "summary" {
				if s, ok := val.(string); ok {
					*acc = append(*acc, s)
				}
			} else {
				collectProse(val, acc)
			}
		}
	case []any:
		for _, item := range t {
			collectProse(item, acc)
		}
	}
}

func TestOpenAPIProseHasNoInternalRefs(t *testing.T) {
	// Self-check first: a pattern that no longer matches its sample is a dead
	// guard (a silent pass), so it is a hard failure, not a quiet green.
	for _, r := range internalRefs {
		if !r.re.MatchString(r.sample) {
			t.Fatalf("internal-ref pattern %q does not match its sample %q; the guard is dead", r.name, r.sample)
		}
	}

	data, err := os.ReadFile(filepath.Join("..", "..", "openapi.json"))
	if err != nil {
		t.Fatalf("read openapi.json: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("openapi.json does not parse: %v", err)
	}

	var prose []string
	collectProse(doc, &prose)
	// The walk must see the whole contract; a near-empty result means the
	// walker broke and the check below would be a vacuous pass.
	if len(prose) < 100 {
		t.Fatalf("prose walk found %d description/summary values; expected the full contract (the walker is broken)", len(prose))
	}

	hits := 0
	for _, s := range prose {
		for _, r := range internalRefs {
			if r.re.MatchString(s) {
				hits++
				t.Errorf("served-contract prose carries an internal %s: %q", r.name, s)
			}
		}
	}
	if hits > 0 {
		t.Fatalf("%d description/summary values carry internal references; the served contract must be clean", hits)
	}
}
