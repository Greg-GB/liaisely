// SPDX-License-Identifier: AGPL-3.0-only

// operator_test.go — LIA-282 CLI pins: the token surface's principal-kind
// flag, in local mode (the CLI talks to the DB file directly; filesystem
// access IS admin there):
//
//   - token add <agent> --kind operator: exit 0, the TokenResult JSON
//     carries kind operator + the lia_ token (printed exactly once)
//   - token add without the flag: the worker default (kind agent)
//   - token list: the kind rides every row (local mode carried it from
//     the start — the pin keeps it there)
//   - an unknown kind: refused with the store's message (non-zero exit)
//   - a kindless re-mint of an operator row preserves the grant
//     (LIA-531); an explicit --kind agent demotes (an explicit act)
package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

func TestOperatorTokenCLI(t *testing.T) {
	v := newVerbApp(t, "default")

	// Mint the operator token: exit 0, the TokenResult carries the kind.
	c := v.tokenCmd(t, "add", "boss", "--kind", "operator")
	if c.code != 0 {
		t.Fatalf("token add --kind operator: exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	var res model.TokenResult
	if err := json.Unmarshal([]byte(c.stdout), &res); err != nil {
		t.Fatalf("token add output is not a TokenResult: %v\n%s", err, c.stdout)
	}
	if res.Agent != "boss" || res.Kind != string(model.AgentKindOperator) || !strings.HasPrefix(res.Token, "lia_") {
		t.Fatalf("token add result = %+v", res)
	}

	// Without the flag: the worker default.
	c = v.tokenCmd(t, "add", "alice")
	if c.code != 0 {
		t.Fatalf("token add alice: exit %d\nstderr: %s", c.code, c.stderr)
	}
	var resA model.TokenResult
	if err := json.Unmarshal([]byte(c.stdout), &resA); err != nil {
		t.Fatalf("token add alice output: %v\n%s", err, c.stdout)
	}
	if resA.Kind != string(model.AgentKindAgent) {
		t.Fatalf("default kind = %q, want %q", resA.Kind, model.AgentKindAgent)
	}

	// token list: the kind rides every row.
	c = v.tokenCmd(t, "list")
	if c.code != 0 {
		t.Fatalf("token list: exit %d\nstderr: %s", c.code, c.stderr)
	}
	var list struct {
		Items []model.TokenInfo `json:"items"`
	}
	if err := json.Unmarshal([]byte(c.stdout), &list); err != nil {
		t.Fatalf("token list output: %v\n%s", err, c.stdout)
	}
	byName := map[string]model.TokenInfo{}
	for _, it := range list.Items {
		byName[it.Agent] = it
	}
	if boss := byName["boss"]; boss.Kind != string(model.AgentKindOperator) || !boss.HasToken {
		t.Fatalf("token list must show boss/operator: %+v", byName)
	}
	if alice := byName["alice"]; alice.Kind != string(model.AgentKindAgent) || !alice.HasToken {
		t.Fatalf("token list must show alice/agent: %+v", byName)
	}

	// An unknown kind is refused (the store validates the value).
	c = v.tokenCmd(t, "add", "guru", "--kind", "guru")
	if c.code == 0 {
		t.Fatalf("unknown kind must be refused, got exit 0: %s", c.stdout)
	}
	if !strings.Contains(c.stderr, "unknown principal kind") {
		t.Fatalf("stderr = %q, want the store's kind refusal", c.stderr)
	}

	// The kindless re-mint law (LIA-531): a plain `token add` (no flag)
	// on an existing row preserves the principal kind — the kind is a
	// grant, not a token property.
	c = v.tokenCmd(t, "add", "boss")
	if c.code != 0 {
		t.Fatalf("kindless re-mint of boss: exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	var resB model.TokenResult
	if err := json.Unmarshal([]byte(c.stdout), &resB); err != nil {
		t.Fatalf("kindless re-mint output: %v\n%s", err, c.stdout)
	}
	if resB.Kind != string(model.AgentKindOperator) {
		t.Fatalf("kindless re-mint kind = %q, want operator (preserved)", resB.Kind)
	}

	// An explicit kind still sets the row: --kind agent demotes.
	c = v.tokenCmd(t, "add", "boss", "--kind", string(model.AgentKindAgent))
	if c.code != 0 {
		t.Fatalf("explicit agent re-mint: exit %d\nstderr: %s", c.code, c.stderr)
	}
	var resC model.TokenResult
	if err := json.Unmarshal([]byte(c.stdout), &resC); err != nil {
		t.Fatalf("explicit agent re-mint output: %v\n%s", err, c.stdout)
	}
	if resC.Kind != string(model.AgentKindAgent) {
		t.Fatalf("explicit agent kind = %q, want agent (the explicit demotion)", resC.Kind)
	}
}
