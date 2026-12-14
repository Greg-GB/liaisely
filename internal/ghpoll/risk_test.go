// SPDX-License-Identifier: AGPL-3.0-only

// risk_test.go — the risk-level gate pin (M13, LIA-575, the owner's
// 2026-11-25 decision): HIGH forces human merge (a free-phase refusal
// that never spends a paid read; the row stays in the active status —
// the human-merge queue — and the refusal names the level); MEDIUM
// passes only with a posted review verdict (pass or fail — a FAIL is
// then refused by the review-verdict gate later in this same chain);
// LOW and ABSENT (pre-v30 rows by construction) pass — byte-for-byte
// today's chain. Order: the owner's opt-out (no-auto) stays gate 0,
// the risk level sits second in the free phase.
package ghpoll

import (
	"context"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/store"
)

func TestRiskGateLevels(t *testing.T) {
	g := riskGate{}
	ctx := context.Background()
	row := func(risk string) *GateInput {
		return &GateInput{TaskRow: &store.TaskRow{Risk: risk}}
	}

	// high: refuses, and the refusal names the level.
	if ok, why := g.Eval(ctx, row("high")); ok {
		t.Fatalf("high must refuse (human merge)")
	} else if !strings.Contains(why, "risk level high") {
		t.Fatalf("high refusal %q must name the level", why)
	}

	// medium with no fact: refuses.
	if ok, _ := g.Eval(ctx, row("medium")); ok {
		t.Fatalf("medium without a posted verdict must refuse")
	}
	// medium with a fact but no verdict yet: refuses.
	if ok, _ := g.Eval(ctx, &GateInput{
		TaskRow: &store.TaskRow{Risk: "medium"},
		PRFact:  &store.PRFactRow{ReviewVerdict: ""},
	}); ok {
		t.Fatalf("medium with an empty verdict must refuse")
	}
	// medium with a posted verdict (pass or fail): this gate passes —
	// the verdict gate is the referee for the FAIL later in the chain.
	for _, verdict := range []string{"pass", "fail"} {
		if ok, why := g.Eval(ctx, &GateInput{
			TaskRow: &store.TaskRow{Risk: "medium"},
			PRFact:  &store.PRFactRow{ReviewVerdict: verdict},
		}); !ok {
			t.Fatalf("medium with a posted %q verdict must pass the risk gate (got %q)", verdict, why)
		}
	}

	// low and absent: pass (the normal chain, unchanged).
	for _, level := range []string{"low", ""} {
		if ok, why := g.Eval(ctx, row(level)); !ok {
			t.Fatalf("risk %q must pass the risk gate (got %q)", level, why)
		}
	}
}

func TestRiskGateOrder(t *testing.T) {
	discard := discardLog()
	// Posture ON: the per-board posture gate (LIA-968) is first, the
	// owner's opt-out second, the risk level third — ahead of every
	// paid read.
	p := NewPolicy(Config{Token: "tok", AutoMergeOn: true}, nil, nil, discard)
	if _, ok := p.free[0].(boardOffGate); !ok {
		t.Fatalf("gate 0 = %T, want boardOffGate (the per-board posture stays ahead)", p.free[0])
	}
	if _, ok := p.free[1].(noAutoLabelGate); !ok {
		t.Fatalf("gate 1 = %T, want noAutoLabelGate (the opt-out stays ahead)", p.free[1])
	}
	if _, ok := p.free[2].(riskGate); !ok {
		t.Fatalf("gate 2 = %T, want riskGate (third in the free phase)", p.free[2])
	}
	// The review-verdict gate stays LAST in the free phase.
	if _, ok := p.free[len(p.free)-1].(reviewVerdictGate); !ok {
		t.Fatalf("last free gate = %T, want reviewVerdictGate", p.free[len(p.free)-1])
	}
	// Posture OFF (the default): the off gate takes gate 0, the
	// board-off gate gate 1, and the order behind is unchanged —
	// opt-out, then risk, …, review-verdict last.
	pOff := NewPolicy(Config{Token: "tok"}, nil, nil, discard)
	if _, ok := pOff.free[0].(autoMergeOffGate); !ok {
		t.Fatalf("gate 0 = %T, want autoMergeOffGate (the posture off)", pOff.free[0])
	}
	if _, ok := pOff.free[1].(boardOffGate); !ok {
		t.Fatalf("gate 1 = %T, want boardOffGate (the per-board posture, LIA-968)", pOff.free[1])
	}
	if _, ok := pOff.free[2].(noAutoLabelGate); !ok {
		t.Fatalf("gate 2 = %T, want noAutoLabelGate (the opt-out stays ahead of the risk)", pOff.free[2])
	}
	if _, ok := pOff.free[3].(riskGate); !ok {
		t.Fatalf("gate 3 = %T, want riskGate (fourth in the free phase, behind the posture gates)", pOff.free[3])
	}
	if _, ok := pOff.free[len(pOff.free)-1].(reviewVerdictGate); !ok {
		t.Fatalf("last free gate = %T, want reviewVerdictGate", pOff.free[len(pOff.free)-1])
	}
}
