// SPDX-License-Identifier: AGPL-3.0-only

// openapi_constants_test.go — the spec's constants drift guard (the
// configdoc idiom applied to the wire contract). openapi.json is the
// type source for clients, and its enums mirror Go constant sets:
// each value in the spec is a constant, and each constant is a value.
// The contract test (TestOpenAPIContract) proves the live server
// ANSWERS the spec; this test proves the spec's ENUMS match the
// constants — in both directions, so a constant added in Go without
// the spec row (the drift class the version-lag check hit live: the
// constant shipped, the spec silently lagged) and a spec value with no
// constant both turn CI red here, at the source. Guard, not
// generation: the spec stays hand-kept; the test keeps it honest.
package api_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/Greg-GB/liaisely/internal/model"
)

// specEnum loads openapi.json (the repo root — the same file the
// contract test loads) and returns the named schema property's enum
// values, in the spec's order.
func specEnum(t *testing.T, schema, prop string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "openapi.json"))
	if err != nil {
		t.Fatalf("read openapi.json: %v", err)
	}
	doc, err := openapi3.NewLoader().LoadFromData(data)
	if err != nil {
		t.Fatalf("openapi.json does not load: %v", err)
	}
	s, ok := doc.Components.Schemas[schema]
	if !ok {
		t.Fatalf("openapi.json has no schema %q", schema)
	}
	p, ok := s.Value.Properties[prop]
	if !ok {
		t.Fatalf("schema %s has no property %q", schema, prop)
	}
	if len(p.Value.Enum) == 0 {
		t.Fatalf("schema %s property %s carries no enum (the guard checks enums; if the spec stopped enumerating, the guard's premise changed — update the test deliberately)", schema, prop)
	}
	out := make([]string, 0, len(p.Value.Enum))
	for _, v := range p.Value.Enum {
		out = append(out, fmt.Sprintf("%v", v))
	}
	return out
}

// checkEnum cross-checks one spec enum against its Go source, both
// directions, with prescriptive failures (the configdoc idiom: the
// message names the exact value that is missing, so the fix is the
// message).
func checkEnum(t *testing.T, where string, specVals, goVals []string) {
	t.Helper()
	inSpec := make(map[string]bool, len(specVals))
	for _, v := range specVals {
		inSpec[v] = true
	}
	inGo := make(map[string]bool, len(goVals))
	for _, v := range goVals {
		inGo[v] = true
	}
	for _, v := range goVals {
		if !inSpec[v] {
			t.Errorf("%s: openapi.json is missing the constant value %q — add it to the spec's enum (the type source must not lag the engine)", where, v)
		}
	}
	for _, v := range specVals {
		if !inGo[v] {
			t.Errorf("%s: openapi.json carries %q with no matching Go constant — the spec must not invent a value the engine cannot emit", where, v)
		}
	}
}

// TestOpenAPIConstants is the drift guard: every spec enum that mirrors
// a Go constant set matches it, both directions. The checked enums:
//
//   - HealthCheck.name <-> the model.HealthCheck* constants (the
//     board-health check vocabulary)
//   - Status.role <-> the model.Role* constants (the workflow status
//     role vocabulary — the spec's status surface; the status KEYS are
//     board-local workflow data, deliberately free-form in the spec)
//   - Event.kind <-> the model.Event* constants (the event vocabulary —
//     the highest-drift surface: every new engine event is a new kind)
//   - Step.state <-> the model.StepState* constants (the checklist's
//     closed state vocabulary — the steps feature, PR 1)
//   - EvidenceEntry.status <-> the model.EvidenceStatus* constants (the
//     structured done-evidence's closed status vocabulary — met | not-met)
func TestOpenAPIConstants(t *testing.T) {
	checkEnum(t, "HealthCheck.name", specEnum(t, "HealthCheck", "name"), []string{
		string(model.HealthCheckDBIntegrity),
		string(model.HealthCheckEventLog),
		string(model.HealthCheckReaper),
		string(model.HealthCheckRetention),
		string(model.HealthCheckLiveness),
		string(model.HealthCheckVersionLag),
	})

	checkEnum(t, "Status.role", specEnum(t, "Status", "role"), []string{
		string(model.RoleStart),
		string(model.RoleReady),
		string(model.RoleActive),
		string(model.RoleReview),
		string(model.RoleEnd),
		string(model.RoleBlocked),
	})

	checkEnum(t, "Event.kind", specEnum(t, "Event", "kind"), []string{
		string(model.EventBoardCreated),
		string(model.EventBoardOwned),
		string(model.EventAccountCreated),
		string(model.EventAccountTokenRevoked),
		string(model.EventWorkflowSet),
		string(model.EventStaleWindowSet),
		string(model.EventGitHubRepoSet),
		string(model.EventTaskCreated),
		string(model.EventTaskMoved),
		string(model.EventTaskRecurred),
		string(model.EventClaimed),
		string(model.EventClaimExpired),
		string(model.EventCeilingReset),
		string(model.EventClaimExempted),
		string(model.EventClaimExemptionEnded),
		string(model.EventCommented),
		string(model.EventMentioned),
		string(model.EventMentionUnresolved),
		string(model.EventApproved),
		string(model.EventRejected),
		string(model.EventRollupReady),
		string(model.EventGateRun),
		string(model.EventGateRefusal),
		string(model.EventBuildBroken),
		string(model.EventBuildClean),
		string(model.EventReviewDecision),
		string(model.EventTaskPatched),
		string(model.EventTaskAmended),
		string(model.EventTaskHandover),
		string(model.EventPRFact),
		string(model.EventIssueFact),
		string(model.EventAutoMerge),
		string(model.EventAutoMergeFailed),
		string(model.EventAutoMergeBoundsSet),
		string(model.EventOwnerPush),
		string(model.EventOwnerPushFailed),
		string(model.EventTokenIssued),
		string(model.EventTokenRevoked),
		string(model.EventAgentConfigured),
		string(model.EventAgentDeleted),
		string(model.EventBoardDeleted),
		string(model.EventTaskDeleted),
		string(model.EventDocCreated),
		string(model.EventDocUpdated),
		string(model.EventDocTransferred),
		string(model.EventDocDeleted),
		string(model.EventMutationRejected),
		string(model.EventRetentionCompact),
		string(model.EventFallbackFired),
		string(model.EventDelivered),
		string(model.EventNotReached),
		string(model.EventWakeLimited),
	})

	// The attention reason vocabulary (M13/M14): the drift that let
	// late-hold out of the spec (LIA-709) is now guarded — a new reason
	// class in the engine must appear in the spec's enum, and a spec value
	// with no engine constant is refused (both directions, like the rest).
	checkEnum(t, "AttentionReason.reason", specEnum(t, "AttentionReason", "reason"), []string{
		string(model.AttentionReviewGate),
		string(model.AttentionMention),
		string(model.AttentionOpsBlock),
		string(model.AttentionMergeGate),
		string(model.AttentionLateHold),
		string(model.AttentionGateEmpty),
		string(model.AttentionReviewEscalated),
	})

	// The checklist's state vocabulary (the steps feature, PR 1): the
	// same two-direction law — a state the engine knows must be in the
	// spec's enum, and a spec value the engine cannot emit is refused.
	checkEnum(t, "Step.state", specEnum(t, "Step", "state"), []string{
		model.StepStatePending,
		model.StepStateDone,
		model.StepStateCancelled,
	})

	// The structured done-evidence's status vocabulary (the evidence
	// feature): the same two-direction law — a status the engine knows
	// must be in the spec's enum, and a spec value the engine cannot
	// emit is refused.
	checkEnum(t, "EvidenceEntry.status", specEnum(t, "EvidenceEntry", "status"), []string{
		model.EvidenceStatusMet,
		model.EvidenceStatusNotMet,
	})
}
