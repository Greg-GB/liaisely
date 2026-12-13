// SPDX-License-Identifier: AGPL-3.0-only

// workflow_authoring_test.go — the docs drift guard for
// docs/workflow-authoring.md: the annotated example workflow in the doc
// is extracted and run through model.ValidateWorkflow, so the example
// cannot rot into something the engine refuses. The doc promises the
// example is "what the engine accepts"; this test makes that true on
// every bar run.
package docs

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// exampleWorkflow extracts the first fenced ```json block from
// workflow-authoring.md and unmarshals it into a model.Workflow.
func exampleWorkflow(t *testing.T) *model.Workflow {
	t.Helper()
	b, err := os.ReadFile("workflow-authoring.md")
	if err != nil {
		t.Fatalf("read workflow-authoring.md: %v", err)
	}
	re := regexp.MustCompile("(?s)```json\n(.*?)\n```")
	m := re.FindSubmatch(b)
	if m == nil {
		t.Fatal("workflow-authoring.md has no fenced ```json example")
	}
	var w model.Workflow
	if err := json.Unmarshal(m[1], &w); err != nil {
		t.Fatalf("the doc's example workflow does not parse: %v", err)
	}
	return &w
}

// TestWorkflowAuthoringExampleValidates: the doc's complete example
// passes the engine's validation law — the example is what the engine
// accepts, byte-for-byte.
func TestWorkflowAuthoringExampleValidates(t *testing.T) {
	w := exampleWorkflow(t)
	if err := model.ValidateWorkflow(w); err != nil {
		t.Errorf("the doc's example workflow is refused by the engine: %s: %s — "+
			"the validation law changed, or the example aged; update the doc", err.Code, err.Message)
	}
}

// TestWorkflowAuthoringExampleIsComplete: the example exercises the whole
// schema — a drift that deletes a top-level block from the doc turns this
// red, so the example stays a complete reference.
func TestWorkflowAuthoringExampleIsComplete(t *testing.T) {
	w := exampleWorkflow(t)
	if len(w.Statuses) == 0 {
		t.Error("the example has no statuses")
	}
	if w.Claim.From == "" || w.Claim.To == "" || w.Claim.TTLMin == 0 {
		t.Error("the example's claim block is incomplete")
	}
	if w.Review.GatedBy == "" {
		t.Error("the example's review.gated_by is absent")
	}
	if len(w.Review.Routing) == 0 {
		t.Error("the example's review.routing is absent")
	}
	hasGate := false
	for _, s := range w.Statuses {
		if s.Gate != nil {
			hasGate = true
		}
	}
	if !hasGate {
		t.Error("the example carries no gate — the gate law is part of the schema")
	}
	if !strings.Contains(string(mustRead(t, "workflow-authoring.md")), "ValidateWorkflowChange") {
		t.Error("the doc no longer states the change-safety law")
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}
