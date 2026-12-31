// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadConfigFile pins the credential-resolution contract: flag/env win over
// the file, the file backfills only empty vars, the top-level keys are a
// consistent lowercase set (a key K seeds LIAISELY_<K>, uppercased, regardless of the key's
// own case), the optional nested "env" object holds VERBATIM env var names
// (the prefix-less LLM_* vars), the reserved "config" key is ignored, a
// missing file is a no-op, an unparseable file (bad JSON or a declared-
// contract violation — a non-string entry in the "env" object) warns
// without crashing or filling, unknown non-scalar sections are TOLERATED
// (TestLoadConfigFileSharedConfigTolerance), and every healthy path
// returns a nil error (only a broken tokenFile declaration refuses —
// TestLoadConfigFileTokenFile).
func TestLoadConfigFile(t *testing.T) {
	touched := []string{"LIAISELY_CONFIG", "LIAISELY_URL", "LIAISELY_TOKEN", "LIAISELY_AGENT", "LIAISELY_BOARD", "LIAISELY_GITHUB_TOKEN", "LIAISELY_AUTO_MERGE", "LIAISELY_AUTO_MERGE_NO_AUTO_LABEL", "LIAISELY_AUTO_MERGE_MAX_FILES", "LIAISELY_AUTO_MERGE_MAX_LINES", "LIAISELY_AUTO_MERGE_BAR_CHECK", "LIAISELY_AUTO_MERGE_FROZEN", "LIAISELY_OTEL", "OTEL", "LLM_BASE_URL", "LLM_MODEL"}
	saved := map[string]string{}
	for _, e := range touched {
		saved[e] = os.Getenv(e)
		os.Unsetenv(e)
	}
	defer func() {
		for _, e := range touched {
			if v := saved[e]; v == "" {
				os.Unsetenv(e)
			} else {
				os.Setenv(e, v)
			}
		}
	}()

	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	// The generic mapping must cover github_token (a server-side var a
	// whitelist would miss) and ignore the reserved "config" key. The
	// all-uppercase top-level "OTEL" pin keeps the law consistent: a
	// top-level key is ALWAYS prefixed, whatever its own case. The nested
	// "env" object holds the verbatim names of the prefix-less LLM_* envs.
	if err := os.WriteFile(cfg, []byte(`{"url":"http://cfg","token":"cfg-tok","agent":"cfg-agent","github_token":"gh-pat","auto_merge":"on","auto_merge_no_auto_label":"noauto","auto_merge_max_files":"5","auto_merge_max_lines":"50","auto_merge_bar_check":"my-bar","auto_merge_frozen":"1","OTEL":"file-otel","env":{"LLM_BASE_URL":"http://llm-cfg","LLM_MODEL":"cfg-model"},"config":"/should/ignore"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Setenv("LIAISELY_CONFIG", cfg)
	os.Setenv("LIAISELY_AGENT", "env-agent") // env must win over the file
	os.Setenv("LLM_MODEL", "env-model")      // env must win over the file (env section)
	if err := loadConfigFile(); err != nil {
		t.Fatalf("healthy config must load without error: %v", err)
	}

	if got := os.Getenv("LIAISELY_URL"); got != "http://cfg" {
		t.Fatalf("file should backfill empty LIAISELY_URL, got %q", got)
	}
	if got := os.Getenv("LIAISELY_TOKEN"); got != "cfg-tok" {
		t.Fatalf("file should backfill empty LIAISELY_TOKEN, got %q", got)
	}
	if got := os.Getenv("LIAISELY_GITHUB_TOKEN"); got != "gh-pat" {
		t.Fatalf("generic mapping should backfill LIAISELY_GITHUB_TOKEN, got %q", got)
	}
	// The auto-merge policy's operator config (M11, LIA-137) rides the
	// same generic mapping: no whitelist change, no code change.
	for _, spec := range []struct{ key, want string }{
		{"LIAISELY_AUTO_MERGE", "on"},
		{"LIAISELY_AUTO_MERGE_NO_AUTO_LABEL", "noauto"},
		{"LIAISELY_AUTO_MERGE_MAX_FILES", "5"},
		{"LIAISELY_AUTO_MERGE_MAX_LINES", "50"},
		{"LIAISELY_AUTO_MERGE_BAR_CHECK", "my-bar"},
		{"LIAISELY_AUTO_MERGE_FROZEN", "1"},
	} {
		if got := os.Getenv(spec.key); got != spec.want {
			t.Fatalf("generic mapping should backfill %s, got %q", spec.key, got)
		}
	}
	if got := os.Getenv("LIAISELY_AGENT"); got != "env-agent" {
		t.Fatalf("set env must win over file, got %q", got)
	}
	if got := os.Getenv("LIAISELY_CONFIG"); got != cfg {
		t.Fatalf("reserved 'config' key must not clobber LIAISELY_CONFIG, got %q", got)
	}

	// Top-level keys are ALWAYS prefixed, whatever their own case: the
	// all-uppercase "OTEL" key seeds LIAISELY_OTEL, never the bare OTEL.
	if got := os.Getenv("LIAISELY_OTEL"); got != "file-otel" {
		t.Fatalf("top-level all-uppercase key must still seed the prefixed LIAISELY_OTEL, got %q", got)
	}
	if got := os.Getenv("OTEL"); got != "" {
		t.Fatalf("top-level all-uppercase key must NOT seed the bare OTEL env var, got %q", got)
	}

	// The "env" section holds verbatim names: it seeds LLM_BASE_URL
	// (not a LIAISELY_-prefixed form), and the env still wins over the
	// section for LLM_MODEL (precedence flag > env > file).
	if got := os.Getenv("LLM_BASE_URL"); got != "http://llm-cfg" {
		t.Fatalf("env section should seed LLM_BASE_URL verbatim, got %q", got)
	}
	if got := os.Getenv("LLM_MODEL"); got != "env-model" {
		t.Fatalf("set env must win over the env section, got %q", got)
	}
	if got := os.Getenv("LIAISELY_LLM_BASE_URL"); got != "" {
		t.Fatalf("env section must not seed the prefixed LIAISELY_LLM_BASE_URL, got %q", got)
	}
	if got := os.Getenv("LIAISELY_LLM_MODEL"); got != "" {
		t.Fatalf("env section must not seed the prefixed LIAISELY_LLM_MODEL, got %q", got)
	}

	// Missing file: no crash, nothing filled.
	os.Setenv("LIAISELY_CONFIG", filepath.Join(dir, "absent.json"))
	os.Unsetenv("LIAISELY_URL")
	if err := loadConfigFile(); err != nil {
		t.Fatalf("absent file must be a silent no-op, got error: %v", err)
	}
	if got := os.Getenv("LIAISELY_URL"); got != "" {
		t.Fatalf("absent file must not fill, got %q", got)
	}

	// Unparseable files: warn, no crash, nothing filled. Invalid JSON and
	// the declared-contract violation (a non-string entry in the "env"
	// object) trip the same law. NOTE: a non-scalar section under a key
	// the CLI does not declare is NO LONGER one of these — the shared-
	// config law skips it (TestLoadConfigFileSharedConfigTolerance).
	for _, spec := range []struct {
		name    string
		body    string
		probe   string // the var that would have been filled by a bad read
		wantGet string // env var to probe after loading (unset beforehand)
	}{{
		name:    "invalid json",
		body:    `{not json`,
		probe:   "LIAISELY_TOKEN",
		wantGet: "LIAISELY_TOKEN",
	}, {
		name:    "non-string entry in the env section",
		body:    `{"env":{"LLM_MODEL":123}}`,
		probe:   "LLM_MODEL",
		wantGet: "LLM_MODEL",
	}} {
		t.Run(spec.name, func(t *testing.T) {
			bad := filepath.Join(dir, spec.name+".json")
			if err := os.WriteFile(bad, []byte(spec.body), 0o600); err != nil {
				t.Fatal(err)
			}
			os.Setenv("LIAISELY_CONFIG", bad)
			os.Unsetenv(spec.probe)
			if err := loadConfigFile(); err != nil {
				t.Fatalf("unparseable file must warn, not refuse: %v", err)
			}
			if got := os.Getenv(spec.wantGet); got != "" {
				t.Fatalf("unparseable file must not fill, got %q", got)
			}
		})
	}
}

// TestLoadConfigFileTokenFile pins the tokenFile law (LIA-735): the
// reserved top-level "tokenFile" key is the file's secret home — a path
// to a file holding the token, never a var name. The path resolves
// relative to the config file's directory (absolute as-is), the content
// is trimmed, and it backfills LIAISELY_TOKEN only when no higher source
// set it (env LIAISELY_TOKEN, then the file's own "token" key, win). A
// tokenFile that is unreadable or empty is a REFUSAL naming the fault —
// fail-closed: a broken authentication declaration is surfaced, never
// swallowed as a silent anonymous call.
// TestLoadConfigFileScalarCoercion pins that a top-level boolean or number
// in the config file is coerced to its string form rather than rejecting the
// whole file over one non-string scalar (LIA-862: the dogfood config carries
// `watch: true`). The sibling string keys must still backfill.
func TestLoadConfigFileScalarCoercion(t *testing.T) {
	touched := []string{"LIAISELY_CONFIG", "LIAISELY_URL", "LIAISELY_WATCH", "LIAISELY_TIMEOUT"}
	saved := map[string]string{}
	for _, e := range touched {
		saved[e] = os.Getenv(e)
		os.Unsetenv(e)
	}
	defer func() {
		for _, e := range touched {
			if v := saved[e]; v == "" {
				os.Unsetenv(e)
			} else {
				os.Setenv(e, v)
			}
		}
	}()

	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	body := `{"url":"http://cfg","watch":true,"timeout":30}`
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Setenv("LIAISELY_CONFIG", cfg)
	if err := loadConfigFile(); err != nil {
		t.Fatalf("a top-level boolean/number must not make the file unparseable: %v", err)
	}
	if got := os.Getenv("LIAISELY_URL"); got != "http://cfg" {
		t.Fatalf("sibling string key must still backfill, got %q", got)
	}
	if got := os.Getenv("LIAISELY_WATCH"); got != "true" {
		t.Fatalf("top-level boolean must coerce to its string form, got %q", got)
	}
	if got := os.Getenv("LIAISELY_TIMEOUT"); got != "30" {
		t.Fatalf("top-level number must coerce to its string form, got %q", got)
	}
}

// TestLoadConfigFileSharedConfigTolerance pins the shared-config tolerance:
// $LIAISELY_CONFIG may name a file another consumer also reads — the pi
// extension's config.json carries watcher keys (boards, wake_filter,
// receipts_row) whose non-scalar sections used to discard the whole file
// with an "unparseable config" warning on EVERY CLI call (the noise the
// row reported: it masked real warnings). The CLI's own keys are scalars,
// so an unknown non-scalar section is SKIPPED, not a rejection: the shared
// connection settings (url, board, agent, tokenFile) keep working, no
// warning prints, and the declared contract still refuses — broken JSON
// warns, and a non-string entry in the "env" object is a shape violation
// (pinned in TestLoadConfigFile).
func TestLoadConfigFileSharedConfigTolerance(t *testing.T) {
	const touched = "LIAISELY_CONFIG LIAISELY_URL LIAISELY_TOKEN LIAISELY_BOARD LIAISELY_AGENT LIAISELY_BOARDS LIAISELY_WATCH LIAISELY_WAKE_FILTER LIAISELY_RECEIPTS_ROW LIAISELY_EXTRA"
	saved := map[string]string{}
	for _, e := range strings.Fields(touched) {
		saved[e] = os.Getenv(e)
		os.Unsetenv(e)
	}
	defer func() {
		for _, e := range strings.Fields(touched) {
			if v := saved[e]; v == "" {
				os.Unsetenv(e)
			} else {
				os.Setenv(e, v)
			}
		}
	}()

	dir := t.TempDir()
	writeCfg := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		os.Setenv("LIAISELY_CONFIG", p)
		return p
	}

	// The pi extension's shape: the shared connection keys + the
	// watcher's sections. The tokenFile rides along (the extension's own
	// secret home — the same key the CLI reserves), the array sections
	// are skipped, the boolean coerces, and NOT ONE warning prints.
	tokFile := filepath.Join(dir, "tok.txt")
	if err := os.WriteFile(tokFile, []byte("ext-tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeCfg("ext.json", `{"url":"http://cfg","board":"probe","agent":"pi","tokenFile":"tok.txt","boards":["probe","cursus"],"watch":true,"wake_filter":["comment","claim"],"receipts_row":"LIA-993"}`)
	c := runCaptured(t, func() int {
		if err := loadConfigFile(); err != nil {
			t.Errorf("the shared config must load, not refuse: %v", err)
		}
		return 0
	})
	if strings.Contains(c.stderr, "unparseable") {
		t.Fatalf("a shared config must not warn: %s", c.stderr)
	}
	for key, want := range map[string]string{
		"LIAISELY_URL":   "http://cfg",
		"LIAISELY_BOARD": "probe",
		"LIAISELY_AGENT": "pi",
		"LIAISELY_TOKEN": "ext-tok",
		"LIAISELY_WATCH": "true",
	} {
		if got := os.Getenv(key); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}
	// The skipped sections must NOT leak into vars: an array is not a
	// value the generic mapping can carry.
	if got := os.Getenv("LIAISELY_BOARDS"); got != "" {
		t.Fatalf("a skipped array section must not fill, got %q", got)
	}
	if got := os.Getenv("LIAISELY_WAKE_FILTER"); got != "" {
		t.Fatalf("a skipped array section must not fill, got %q", got)
	}

	// An object under a non-env key: skipped (the old law rejected the
	// whole file over it). Nothing fills, nothing warns.
	os.Unsetenv("LIAISELY_URL")
	writeCfg("obj.json", `{"url":{"nested":true}}`)
	c = runCaptured(t, func() int {
		if err := loadConfigFile(); err != nil {
			t.Errorf("a skipped section must not refuse: %v", err)
		}
		return 0
	})
	if strings.Contains(c.stderr, "unparseable") {
		t.Fatalf("a skipped section must not warn: %s", c.stderr)
	}
	if got := os.Getenv("LIAISELY_URL"); got != "" {
		t.Fatalf("a skipped section must not fill, got %q", got)
	}

	// Arrays and nulls under unknown keys: the same skip.
	writeCfg("arr.json", `{"extra":["a",1,null],"nil":null}`)
	c = runCaptured(t, func() int {
		if err := loadConfigFile(); err != nil {
			t.Errorf("array/null sections must not refuse: %v", err)
		}
		return 0
	})
	if strings.Contains(c.stderr, "unparseable") {
		t.Fatalf("array/null sections must not warn: %s", c.stderr)
	}
	if got := os.Getenv("LIAISELY_EXTRA"); got != "" {
		t.Fatalf("an array section must not fill, got %q", got)
	}

	// The tolerance does not soften the declared contract: broken JSON
	// still warns (the warning path stays pinned).
	writeCfg("bad.json", `{not json`)
	c = runCaptured(t, func() int {
		if err := loadConfigFile(); err != nil {
			t.Errorf("broken JSON must warn, not refuse: %v", err)
		}
		return 0
	})
	if !strings.Contains(c.stderr, "unparseable") {
		t.Fatalf("broken JSON must still warn: %q", c.stderr)
	}
}

func TestLoadConfigFileTokenFile(t *testing.T) {
	const touched = "LIAISELY_CONFIG LIAISELY_URL LIAISELY_TOKEN LIAISELY_AGENT LIAISELY_BOARD"
	saved := map[string]string{}
	for _, e := range strings.Fields(touched) {
		saved[e] = os.Getenv(e)
		os.Unsetenv(e)
	}
	defer func() {
		for _, e := range strings.Fields(touched) {
			if v := saved[e]; v == "" {
				os.Unsetenv(e)
			} else {
				os.Setenv(e, v)
			}
		}
	}()

	dir := t.TempDir()
	other := t.TempDir()

	writeCfg := func(body string) string {
		p := filepath.Join(dir, "cfg.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		os.Setenv("LIAISELY_CONFIG", p)
		return p
	}

	t.Run("relative path resolves against the config dir, trimmed", func(t *testing.T) {
		os.Unsetenv("LIAISELY_TOKEN")
		if err := os.WriteFile(filepath.Join(dir, "tok.txt"), []byte("  tok-rel  \n"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeCfg(`{"url":"http://cfg","tokenFile":"tok.txt"}`)
		if err := loadConfigFile(); err != nil {
			t.Fatalf("readable tokenFile must load: %v", err)
		}
		if got := os.Getenv("LIAISELY_TOKEN"); got != "tok-rel" {
			t.Fatalf("tokenFile (relative to the config dir, trimmed) must backfill LIAISELY_TOKEN, got %q", got)
		}
	})

	t.Run("absolute path is used as-is", func(t *testing.T) {
		os.Unsetenv("LIAISELY_TOKEN")
		abs := filepath.Join(other, "abs-tok.txt")
		if err := os.WriteFile(abs, []byte("tok-abs"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeCfg(`{"url":"http://cfg","tokenFile":"` + abs + `"}`)
		if err := loadConfigFile(); err != nil {
			t.Fatalf("readable absolute tokenFile must load: %v", err)
		}
		if got := os.Getenv("LIAISELY_TOKEN"); got != "tok-abs" {
			t.Fatalf("absolute tokenFile must be used as-is, got %q", got)
		}
	})

	t.Run("the file's token key beats tokenFile", func(t *testing.T) {
		os.Unsetenv("LIAISELY_TOKEN")
		if err := os.WriteFile(filepath.Join(dir, "tok.txt"), []byte("tok-file-home"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeCfg(`{"url":"http://cfg","token":"tok-inline","tokenFile":"tok.txt"}`)
		if err := loadConfigFile(); err != nil {
			t.Fatalf("load: %v", err)
		}
		if got := os.Getenv("LIAISELY_TOKEN"); got != "tok-inline" {
			t.Fatalf("the file's own token key must win over tokenFile, got %q", got)
		}
	})

	t.Run("a set env token beats tokenFile", func(t *testing.T) {
		os.Unsetenv("LIAISELY_TOKEN")
		if err := os.WriteFile(filepath.Join(dir, "tok.txt"), []byte("tok-file-home"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeCfg(`{"url":"http://cfg","tokenFile":"tok.txt"}`)
		os.Setenv("LIAISELY_TOKEN", "tok-env")
		if err := loadConfigFile(); err != nil {
			t.Fatalf("load: %v", err)
		}
		if got := os.Getenv("LIAISELY_TOKEN"); got != "tok-env" {
			t.Fatalf("a set LIAISELY_TOKEN must win over tokenFile, got %q", got)
		}
	})

	t.Run("an unreadable tokenFile is a refusal naming the fault", func(t *testing.T) {
		os.Unsetenv("LIAISELY_TOKEN")
		writeCfg(`{"url":"http://cfg","tokenFile":"missing.txt"}`)
		err := loadConfigFile()
		if err == nil {
			t.Fatal("an unreadable tokenFile must refuse, got nil")
		}
		for _, want := range []string{"tokenFile", "missing.txt"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("refusal must name the fault (%q): %v", want, err)
			}
		}
		if got := os.Getenv("LIAISELY_TOKEN"); got != "" {
			t.Fatalf("a refused tokenFile must not backfill LIAISELY_TOKEN, got %q", got)
		}
	})

	t.Run("an empty tokenFile is a refusal", func(t *testing.T) {
		os.Unsetenv("LIAISELY_TOKEN")
		if err := os.WriteFile(filepath.Join(dir, "empty.txt"), []byte("   \n"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeCfg(`{"url":"http://cfg","tokenFile":"empty.txt"}`)
		err := loadConfigFile()
		if err == nil {
			t.Fatal("an empty tokenFile must refuse, got nil")
		}
		if !strings.Contains(err.Error(), "empty") {
			t.Fatalf("refusal must name the empty file: %v", err)
		}
	})

	t.Run("the key is reserved whatever its case", func(t *testing.T) {
		os.Unsetenv("LIAISELY_TOKEN")
		if err := os.WriteFile(filepath.Join(dir, "caps.txt"), []byte("tok-caps"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeCfg(`{"url":"http://cfg","TokenFile":"caps.txt"}`)
		if err := loadConfigFile(); err != nil {
			t.Fatalf("load: %v", err)
		}
		if got := os.Getenv("LIAISELY_TOKENFILE"); got != "" {
			t.Fatalf("tokenFile (any case) must never seed a LIAISELY_TOKENFILE var, got %q", got)
		}
		if got := os.Getenv("LIAISELY_TOKEN"); got != "tok-caps" {
			t.Fatalf("a capitalized TokenFile key must still be the reserved secret home, got %q", got)
		}
	})

	t.Run("an empty tokenFile value is a no-op", func(t *testing.T) {
		os.Unsetenv("LIAISELY_TOKEN")
		writeCfg(`{"url":"http://cfg","tokenFile":""}`)
		if err := loadConfigFile(); err != nil {
			t.Fatalf("empty tokenFile value must be ignored (no-op): %v", err)
		}
		if got := os.Getenv("LIAISELY_TOKEN"); got != "" {
			t.Fatalf("no tokenFile must not backfill LIAISELY_TOKEN, got %q", got)
		}
	})
}

// TestResolveGitHubConfig pins the single-credential contract
// (LIA-208, owner decision 2026-11-12): LIAISELY_GITHUB_TOKEN is the
// poller's ONE operator credential — gate reads and the merge act ride
// on it — and an unset or whitespace-only value yields the zero
// Config (no poller, no policy, zero outbound calls).
func TestResolveGitHubConfig(t *testing.T) {
	cases := []struct {
		name    string
		read    string
		wantTok string
	}{
		{"unset, zero config", "", ""},
		{"set, the one credential", "read-pat", "read-pat"},
		{"whitespace, zero config", "   ", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LIAISELY_GITHUB_TOKEN", tc.read)
			got := resolveGitHubConfig()
			if got.Token != tc.wantTok {
				t.Fatalf("resolveGitHubConfig().Token = %q, want %q", got.Token, tc.wantTok)
			}
		})
	}
}

// TestResolveGiteaConfig pins the Gitea observation knobs' law
// (LIA-1453, LIA-1449 layer 2): both unset = OFF (the zero values — no
// client, the layer-1 skip byte-for-byte); both set = the endpoint +
// the read-only token (trimmed); a PARTIAL set or a malformed URL is
// the named error (the all-or-nothing law — the app-credential
// precedent: a partial credential can never work, and it must say so
// at boot, never silently default).
func TestResolveGiteaConfig(t *testing.T) {
	cases := []struct {
		name    string
		url     string
		token   string
		wantURL string
		wantTok string
		wantErr bool
	}{
		{"unset, zero config", "", "", "", "", false},
		{"both set", "http://gitea.example.com:3000", "ro-tok", "http://gitea.example.com:3000", "ro-tok", false},
		{"whitespace trimmed", "  http://forge.example:3000  ", "  ro-tok  ", "http://forge.example:3000", "ro-tok", false},
		{"whitespace-only pair is unset", "   ", "   ", "", "", false},
		{"url only: partial set", "http://forge.example:3000", "", "", "", true},
		{"token only: partial set", "", "ro-tok", "", "", true},
		{"non-http scheme", "ftp://forge.example", "ro-tok", "", "", true},
		{"no host", "http://", "ro-tok", "", "", true},
		{"unparseable url", "http://%nope", "ro-tok", "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LIAISELY_GITEA_URL", tc.url)
			t.Setenv("LIAISELY_GITEA_TOKEN", tc.token)
			gotURL, gotTok, err := resolveGiteaConfig()
			if (err != nil) != tc.wantErr {
				t.Fatalf("resolveGiteaConfig() err = %v, wantErr %v", err, tc.wantErr)
			}
			if err == nil && (gotURL != tc.wantURL || gotTok != tc.wantTok) {
				t.Fatalf("resolveGiteaConfig() = (%q, %q), want (%q, %q)", gotURL, gotTok, tc.wantURL, tc.wantTok)
			}
		})
	}
}

// TestUsageDocumentsGitHubCredential pins the documented env surface of
// the serve help (this change removed LIAISELY_GITHUB_MERGE_TOKEN —
// single-credential mode, LIA-208, is the only PAT mode): the usage
// index names the one credential and the policy's kill switch, and no
// longer the removed override.
func TestUsageDocumentsGitHubCredential(t *testing.T) {
	a := &App{Version: "test"}
	c := runCaptured(t, func() int { return a.usageFail("x") })
	if c.code != 1 {
		t.Fatalf("usageFail code = %d, want 1", c.code)
	}
	for _, want := range []string{"USAGE", "LIAISELY_GITHUB_TOKEN", "LIAISELY_AUTO_MERGE_FROZEN"} {
		if !strings.Contains(c.stderr, want) {
			t.Fatalf("usage must document %s", want)
		}
	}
	if strings.Contains(c.stderr, "LIAISELY_GITHUB_MERGE_TOKEN") {
		t.Fatal("usage must not document LIAISELY_GITHUB_MERGE_TOKEN (removed — single-credential mode is the only PAT mode)")
	}
}
