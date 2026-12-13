// SPDX-License-Identifier: AGPL-3.0-only

// reviewrouting_test.go — the R2 model layer (LIA-725,
// docs/review-rules.md §2/§3): the closed condition vocabulary
// (ParseReviewCondition — an unparseable condition is refused at the
// model layer, the config surface), the routing entry's class law, the
// table's validation (first-match-wins, default last, the entries are
// named conditions), and the review-config equality law (the
// no-churn check ignores gated_by — the gate is the gate, the routing
// is the routing). Pure model tests, no DB.
package model

import (
	"strings"
	"testing"
)

func TestParseReviewConditionClosedVocabulary(t *testing.T) {
	cases := []struct {
		cond     string
		wantKind string
		wantArg  string
		wantOK   bool
	}{
		{"label:no-review", "label", "no-review", true},
		{"label:critical", "label", "critical", true},
		{"sensitive", "sensitive", "", true},
		{"touches:internal/store/", "touches", "internal/store/", true},
		{"touches:openapi.json", "touches", "openapi.json", true},
		{"touches_core:internal/logic/", "touches_core", "internal/logic/", true},
		{"diff_over", "diff_over", "", true},
		{"diff_over:50", "diff_over", "50", true},
		{"multi_author", "multi_author", "", true},
		{"owner-named", "owner-named", "", true},
		{"default", "default", "", true},
		// Not in the vocabulary — refused (a new condition is a new
		// pinned law, not a spelling). A refusal carries no partial
		// kind: the parser's answer is ("", "", false).
		{"label:", "", "", false},
		{"touches:", "", "", false},
		{"touches_core:", "", "", false},
		{"diff_over:abc", "", "", false},
		{"diff_over:", "", "", false},
		{"touch:internal/", "", "", false},
		{"", "", "", false},
		{"LABEL:no-review", "", "", false},
	}
	for _, tc := range cases {
		kind, arg, ok := ParseReviewCondition(tc.cond)
		if ok != tc.wantOK || kind != tc.wantKind || arg != tc.wantArg {
			t.Errorf("ParseReviewCondition(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.cond, kind, arg, ok, tc.wantKind, tc.wantArg, tc.wantOK)
		}
	}
}

func TestParseReviewConditionDiffOverDigits(t *testing.T) {
	if _, _, ok := ParseReviewCondition("diff_over:0"); ok {
		t.Error("diff_over:0 must be refused (a bound of zero changed files matches everything)")
	}
	if _, arg, ok := ParseReviewCondition("diff_over:20"); !ok || arg != "20" {
		t.Errorf("diff_over:20 = (%q, %v), want (20, true)", arg, ok)
	}
	if _, _, ok := ParseReviewCondition("diff_over: 50"); ok {
		t.Error("diff_over: 50 (space) must be refused — the arg is the digits, verbatim")
	}
}

func TestReviewClassVocabulary(t *testing.T) {
	for _, c := range []string{ReviewClassNone, ReviewClassAgent, ReviewClassHuman} {
		if c == "" {
			t.Fatal("the class constants must be named values")
		}
	}
	if ReviewClassNone == ReviewClassAgent || ReviewClassAgent == ReviewClassHuman {
		t.Fatal("the three classes must be distinct strings")
	}
}

func TestReviewConfsEqualIgnoresGatedBy(t *testing.T) {
	base := ReviewConf{
		GatedBy:        "reviewer",
		Routing:        []ReviewRule{{If: "sensitive", Class: ReviewClassHuman}},
		SensitivePaths: []string{"openapi.json", "internal/store/"},
	}
	// Identical substance → equal.
	if !ReviewConfsEqual(base, base) {
		t.Error("a config must equal itself")
	}
	// gated_by differs, everything else equal → STILL equal (the gate
	// is the gate; the no-churn check is over the routing substance).
	other := base
	other.GatedBy = "none"
	if !ReviewConfsEqual(base, other) {
		t.Error("gated_by is excluded from the routing equality")
	}
	// The routing differs → not equal.
	other = base
	other.Routing = []ReviewRule{{If: "sensitive", Class: ReviewClassAgent}}
	if ReviewConfsEqual(base, other) {
		t.Error("a routing-class change is a substance change")
	}
	// The list differs → not equal.
	other = base
	other.SensitivePaths = []string{"openapi.json"}
	if ReviewConfsEqual(base, other) {
		t.Error("a sensitive-paths change is a substance change")
	}
	// Nil vs empty routing → equal (an absent table and an empty table
	// compute the same class: none, the default).
	a := ReviewConf{GatedBy: "reviewer"}
	b := ReviewConf{GatedBy: "reviewer", Routing: []ReviewRule{}}
	if !ReviewConfsEqual(a, b) {
		t.Error("nil and empty routing are the same substance")
	}
}

func TestWorkflowValidationRoutingTable(t *testing.T) {
	valid := cloneW1()
	valid.Review = ReviewConf{
		GatedBy:        "reviewer",
		Routing:        []ReviewRule{{If: "label:critical", Class: ReviewClassHuman}, {If: "default", Class: ReviewClassNone}},
		SensitivePaths: []string{"openapi.json"},
	}
	if err := ValidateWorkflow(valid); err != nil {
		t.Fatalf("a valid routing table must pass: %v", err)
	}

	cases := []struct {
		name  string
		apply func(*Workflow)
	}{
		{"unparseable_condition", func(wf *Workflow) {
			wf.Review.Routing = []ReviewRule{{If: "everything", Class: ReviewClassAgent}}
		}},
		{"bad_class", func(wf *Workflow) {
			wf.Review.Routing = []ReviewRule{{If: "sensitive", Class: "committee"}}
		}},
		{"default_not_last", func(wf *Workflow) {
			wf.Review.Routing = []ReviewRule{{If: "default", Class: ReviewClassNone}, {If: "sensitive", Class: ReviewClassHuman}}
		}},
		{"two_defaults", func(wf *Workflow) {
			wf.Review.Routing = []ReviewRule{{If: "sensitive", Class: ReviewClassHuman}, {If: "default", Class: ReviewClassNone}, {If: "default", Class: ReviewClassNone}}
		}},
		{"empty_sensitive_path", func(wf *Workflow) {
			wf.Review.SensitivePaths = []string{"openapi.json", ""}
		}},
	}
	for _, tc := range cases {
		wf := cloneW1()
		wf.Review = ReviewConf{GatedBy: "reviewer"}
		tc.apply(wf)
		if err := ValidateWorkflow(wf); err == nil {
			t.Errorf("%s: expected a refusal, got valid", tc.name)
		}
	}
}

func TestDefaultReviewRoutingTableShape(t *testing.T) {
	// The proposed default table (docs §2): well-formed, and the
	// default entry is last (the validation law).
	for i, rule := range DefaultReviewRouting {
		if _, _, ok := ParseReviewCondition(rule.If); !ok {
			t.Errorf("DefaultReviewRouting[%d].If %q is not a named condition", i, rule.If)
		}
		switch rule.Class {
		case ReviewClassNone, ReviewClassAgent, ReviewClassHuman:
		default:
			t.Errorf("DefaultReviewRouting[%d].Class %q is not a named class", i, rule.Class)
		}
	}
	last := DefaultReviewRouting[len(DefaultReviewRouting)-1]
	if last.If != "default" {
		t.Errorf("the default entry must be last, got %q", last.If)
	}
	joined := ""
	for _, r := range DefaultReviewRouting {
		joined += r.If + ","
	}
	if !strings.Contains(joined, "sensitive,") {
		t.Error("the default table must carry the sensitive condition (the one-list-two-readers anchor)")
	}
}
