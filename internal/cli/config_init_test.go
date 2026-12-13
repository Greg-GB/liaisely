// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// clearLiaiselyEnv saves and unsets every LIAISELY_* / LLM_* var in the
// process env (a stray LIAISELY_URL would silently switch the verb to
// remote mode; a stray LLM_* would leak into the "env" section), and
// restores them all when the test ends.
func clearLiaiselyEnv(t *testing.T) {
	t.Helper()
	saved := map[string]string{}
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(k, "LIAISELY_") || strings.HasPrefix(k, "LLM_") {
			saved[k] = os.Getenv(k)
			os.Unsetenv(k)
		}
	}
	t.Cleanup(func() {
		for k, v := range saved {
			os.Setenv(k, v)
		}
	})
}

// TestConfigInitRoundTrip — the acceptance core: with LIAISELY_CONFIG
// pointed at a temp dir and LIAISELY_URL/TOKEN/AGENT set, init writes the
// file with mode 0600; the existing reader parses it; a subsequent run
// with the env vars cleared backfills the same values (round trip).
func TestConfigInitRoundTrip(t *testing.T) {
	clearLiaiselyEnv(t)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "nested", "config.json") // forces the MkdirAll
	const (
		url    = "http://127.0.0.1:8790"
		token  = "init-secret-token"
		agent  = "init-agent"
		llmMod = "init-model"
	)
	os.Setenv("LIAISELY_CONFIG", cfg)
	os.Setenv("LIAISELY_URL", url)
	os.Setenv("LIAISELY_TOKEN", token)
	os.Setenv("LIAISELY_AGENT", agent)
	os.Setenv("LLM_MODEL", llmMod)
	os.Setenv("LIAISELY_BOARD", "") // empty value: omitted from the file

	a := &App{Version: "test"}
	c := runCaptured(t, func() int { return a.dispatch("config", []string{"init"}) })
	if c.code != 0 {
		t.Fatalf("config init: exit %d\nstdout: %s\nstderr: %s", c.code, c.stdout, c.stderr)
	}
	var out struct {
		Path string `json:"path"`
		Keys int    `json:"keys"`
	}
	if err := json.Unmarshal([]byte(c.stdout), &out); err != nil {
		t.Fatalf("config init: bad JSON: %v\n%s", err, c.stdout)
	}
	if out.Path != cfg || out.Keys != 4 { // url, token, agent, env.LLM_MODEL (board omitted)
		t.Fatalf("config init emit = %+v, want path %s with 4 keys", out, cfg)
	}
	// stdout carries the path and the key count — never a value.
	for _, v := range []string{url, token, agent, llmMod} {
		if strings.Contains(c.stdout, v) {
			t.Fatalf("config init stdout carries a value: %q", v)
		}
	}
	// The file on disk: mode 0600 (it carries the token), the shape the
	// reader accepts.
	fi, err := os.Stat(cfg)
	if err != nil {
		t.Fatalf("config file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("config file mode %o, want 0600", fi.Mode().Perm())
	}
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var onDisk map[string]any
	if err := json.Unmarshal(b, &onDisk); err != nil {
		t.Fatalf("config file is not JSON: %v\n%s", err, b)
	}
	if onDisk["url"] != url || onDisk["token"] != token || onDisk["agent"] != agent {
		t.Fatalf("top-level mapping wrong: %s", b)
	}
	envSec, ok := onDisk["env"].(map[string]any)
	if !ok || envSec["LLM_MODEL"] != llmMod {
		t.Fatalf("env section wrong: %s", b)
	}
	if _, present := onDisk["board"]; present {
		t.Fatalf("empty value must be omitted: %s", b)
	}

	// The round trip: clear the vars (keep LIAISELY_CONFIG), the reader
	// backfills the same values.
	for _, k := range []string{"LIAISELY_URL", "LIAISELY_TOKEN", "LIAISELY_AGENT", "LLM_MODEL"} {
		os.Unsetenv(k)
	}
	loadConfigFile()
	if got := os.Getenv("LIAISELY_URL"); got != url {
		t.Fatalf("round trip: LIAISELY_URL = %q, want %q", got, url)
	}
	if got := os.Getenv("LIAISELY_TOKEN"); got != token {
		t.Fatalf("round trip: LIAISELY_TOKEN = %q, want %q", got, token)
	}
	if got := os.Getenv("LIAISELY_AGENT"); got != agent {
		t.Fatalf("round trip: LIAISELY_AGENT = %q, want %q", got, agent)
	}
	if got := os.Getenv("LLM_MODEL"); got != llmMod {
		t.Fatalf("round trip: LLM_MODEL = %q, want %q", got, llmMod)
	}
}

// TestConfigInitRefusesExisting — a second init: the named error, the
// file unchanged (byte-identical).
func TestConfigInitRefusesExisting(t *testing.T) {
	clearLiaiselyEnv(t)
	cfg := filepath.Join(t.TempDir(), "config.json")
	os.Setenv("LIAISELY_CONFIG", cfg)
	os.Setenv("LIAISELY_URL", "http://127.0.0.1:8790")
	os.Setenv("LIAISELY_TOKEN", "init-secret-token")
	a := &App{Version: "test"}

	c := runCaptured(t, func() int { return a.dispatch("config", []string{"init"}) })
	if c.code != 0 {
		t.Fatalf("config init: exit %d: %s", c.code, c.stderr)
	}
	before, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c = runCaptured(t, func() int { return a.dispatch("config", []string{"init"}) })
	if c.code == 0 {
		t.Fatalf("second config init: exit 0, want a refusal")
	}
	if !strings.Contains(c.stderr, "already exists") || !strings.Contains(c.stderr, "BAD_REQUEST") {
		t.Fatalf("second config init: stderr must name the existing file with the canonical code: %s", c.stderr)
	}
	after, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("refused init must leave the file byte-identical")
	}
}

// TestConfigInitNothingSet — no LIAISELY_* vars set: the named error
// pointing at the config reference, no file created.
func TestConfigInitNothingSet(t *testing.T) {
	clearLiaiselyEnv(t)
	cfg := filepath.Join(t.TempDir(), "config.json")
	os.Setenv("LIAISELY_CONFIG", cfg) // the path is set; no values are

	a := &App{Version: "test"}
	c := runCaptured(t, func() int { return a.dispatch("config", []string{"init"}) })
	if c.code == 0 {
		t.Fatalf("config init with nothing set: exit 0, want the named error")
	}
	if !strings.Contains(c.stderr, "configuration.md") || !strings.Contains(c.stderr, "BAD_REQUEST") {
		t.Fatalf("config init: stderr must name the error and point at the config reference: %s", c.stderr)
	}
	if _, err := os.Stat(cfg); !os.IsNotExist(err) {
		t.Fatalf("no file may be created when nothing is set (err = %v)", err)
	}
}

// TestConfigInitRouting — the verb grammar: no subcommand, an unknown
// subcommand, and a stray positional are usage refusals; --help is not a
// failure.
func TestConfigInitRouting(t *testing.T) {
	clearLiaiselyEnv(t)
	a := &App{Version: "test"}

	c := runCaptured(t, func() int { return a.dispatch("config", nil) })
	if c.code == 0 || !strings.Contains(c.stderr, "need a subcommand") {
		t.Fatalf("config (no subcommand): code %d, stderr %q", c.code, c.stderr)
	}
	c = runCaptured(t, func() int { return a.dispatch("config", []string{"bogus"}) })
	if c.code == 0 || !strings.Contains(c.stderr, "unknown subcommand") {
		t.Fatalf("config bogus: code %d, stderr %q", c.code, c.stderr)
	}
	c = runCaptured(t, func() int { return a.dispatch("config", []string{"init", "stray"}) })
	if c.code == 0 || !strings.Contains(c.stderr, "takes no arguments") {
		t.Fatalf("config init stray: code %d, stderr %q", c.code, c.stderr)
	}
	c = runCaptured(t, func() int { return a.dispatch("config", []string{"--help"}) })
	if c.code != 0 {
		t.Fatalf("config --help: code %d, stderr %q", c.code, c.stderr)
	}
}
