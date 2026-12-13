// SPDX-License-Identifier: AGPL-3.0-only

// hermetic_test.go — the config-file hermeticity law for the mcp
// subprocess tests (M13, LIA-427; the cli twin is testEnv in
// internal/cli/contract_test.go, LIA-407).
//
// The mcp tests spawn the CLI binary as a subprocess. The CLI reads
// two configuration surfaces (owner decision 2026-11-12): the
// variable plane (the LIAISELY_* and LLM_* env vars) and the file
// plane (config.json under $LIAISELY_CONFIG or the XDG default, whose
// 'url' backfills an EMPTY LIAISELY_URL at CLI start). The mcp spawn
// sites previously set no env at all — no plane covered — so on a
// host with a user config file (the documented agent-host setup) the
// inherited XDG_CONFIG_HOME hands the subprocess the user's config
// and every local-mode verb reds with "init is a local-mode command;
// clear LIAISELY_URL". mcpEnv is the single choke point: every
// binPath spawn site in this package goes through it.
package mcp_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// mcpEnv is the subprocess environment for the mcp tests: the host
// environment with the LIAISELY_* and LLM_* controls stripped (a
// stray LIAISELY_URL would silently switch commands to remote mode; a
// stray LLM_BASE_URL would silently enable the digest's prose layer
// against the host's LLM; a stray LIAISELY_CONFIG would point the CLI
// at a user config file), then the per-test overrides with
// XDG_CONFIG_HOME pinned to a fresh per-test directory (the file
// plane — the user's config.json is never read). An explicit
// XDG_CONFIG_HOME from the caller still wins (LIA-427).
func mcpEnv(t *testing.T, over map[string]string) []string {
	t.Helper()
	ovr := make(map[string]string, len(over)+1)
	for k, v := range over {
		ovr[k] = v
	}
	if _, ok := ovr["XDG_CONFIG_HOME"]; !ok {
		ovr["XDG_CONFIG_HOME"] = t.TempDir()
	}
	var out []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "LIAISELY_") || strings.HasPrefix(kv, "LLM_") {
			continue
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(ovr))
	for k := range ovr {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+ovr[k])
	}
	return out
}

// TestHermeticMCPConfigFile — the pin's fixture (the LIA-427
// acceptance): during the run a config file carrying 'url' sits at the
// default path (the parent XDG_CONFIG_HOME points at a temp user home
// containing it — the exact observed host condition, self-contained,
// no real home touched) and the local-mode init still passes. If the
// pin regresses, the subprocess inherits the poisoned XDG_CONFIG_HOME,
// reads the config, and init reds with the leak message.
func TestHermeticMCPConfigFile(t *testing.T) {
	userHome := t.TempDir()
	cfgDir := filepath.Join(userHome, "liaisely")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"url":"http://127.0.0.1:1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// The host condition the fix must survive: a user config with
	// 'url' at the XDG default path.
	t.Setenv("XDG_CONFIG_HOME", userHome)
	cmd := exec.Command(binPath, "init", "--db", filepath.Join(t.TempDir(), "probe.db"))
	cmd.Env = mcpEnv(t, nil)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("local-mode init red under a user config file (the LIA-427 leak): %v\n%s", err, out)
	}
}
