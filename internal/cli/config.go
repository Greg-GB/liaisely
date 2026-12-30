// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
)

// configPath resolves the config file location: $LIAISELY_CONFIG if set, else
// <UserConfigDir>/liaisely/config.json (~/.config/liaisely/config.json on
// Linux, honouring XDG_CONFIG_HOME). A path — not a secret — so it is safe to
// carry in the env even under name-based redaction.
func configPath() string {
	if p := os.Getenv("LIAISELY_CONFIG"); p != "" {
		return p
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "liaisely", "config.json")
}

// readConfigMap reads the config file. Its shape (owner decision
// 2026-11-12: the top-level names stay a consistent lowercase set):
//
//	{
//	  "url": "http://…",          // string value → generic mapping
//	  "env": { "LLM_BASE_URL": "…", "LLM_MODEL": "…" }  // optional section
//	}
//
// Top-level string values are generic keys; the single optional nested
// object "env" (case-insensitive) holds VERBATIM env var names for the
// vars without the LIAISELY_ prefix. It returns (nil, nil) when the file
// is absent (env-only setup is normal) and (nil, err) when it exists but
// breaks the DECLARED contract: invalid JSON, or a non-string entry
// inside the "env" object.
//
// Tolerance (the shared-config law): a top-level section that is neither
// a scalar nor the declared "env" object — an object, an array, a null —
// is SKIPPED, not a rejection. The path in $LIAISELY_CONFIG is shared
// with other consumers (the pi extension's config.json carries watcher
// keys — boards, watch, wake_filter, receipts_row — whose non-scalar
// sections used to discard the whole file, printing "unparseable config"
// on every single CLI call and masking real warnings). The CLI's own
// keys are scalars, so an unknown non-scalar section can hold nothing
// this parser could have used: skipping keeps the shared connection
// settings (url, token, agent, tokenFile) working, which is the point of
// a shared file. A genuinely broken declaration still refuses at its own
// gate (the tokenFile law below), and broken JSON still warns.
func readConfigMap(path string) (map[string]string, map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, nil // absent: not an error
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, nil, err
	}
	m := make(map[string]string, len(raw))
	var envSection map[string]string
	for k, v := range raw {
		switch val := v.(type) {
		case string:
			m[k] = val
		case bool:
			// A top-level boolean is a config value like any other (the
			// dogfood config's `watch: true`): coerce it to its string
			// form so the file stays parseable. The env-var mapping wants
			// strings, and rejecting the whole file over one scalar would
			// discard the sibling keys (url/board/agent/tokenFile) with it.
			m[k] = strconv.FormatBool(val)
		case float64:
			// A top-level number (a port, a timeout) coerces the same way.
			m[k] = strconv.FormatFloat(val, 'f', -1, 64)
		case map[string]any:
			if !strings.EqualFold(k, "env") {
				// Another consumer's section (the shared-config law,
				// above): the CLI's own keys are scalars, so skip it
				// rather than discard the whole file.
				continue
			}
			envSection = make(map[string]string, len(val))
			for ek, ev := range val {
				s, ok := ev.(string)
				if !ok {
					return nil, nil, fmt.Errorf("env.%s is not a string value", ek)
				}
				envSection[ek] = s
			}
		default:
			// Arrays, nulls, and any other non-scalar under a key the
			// CLI does not declare: the same skip (the shared-config
			// law, above).
			continue
		}
	}
	return m, envSection, nil
}

// loadConfigFile is called once at CLI start. It backfills any EMPTY env
// var from the config file (owner directive 2026-11-12: every documented
// env var is settable in the file), by two consistent rules:
//
//  1. a top-level key K seeds LIAISELY_<K> (uppercased) — the generic
//     mapping, not a whitelist: every current and future LIAISELY_* var
//     (url, token, agent, board, github_token, otel, otel_endpoint, …) is
//     covered with no code change;
//  2. the optional nested "env" object holds env var names VERBATIM — the
//     home for the vars without the LIAISELY_ prefix (LLM_BASE_URL,
//     LLM_MODEL), so the top-level keys stay a consistent lowercase set.
//
// A set env var always wins (precedence flag > env > file); the file only
// fills the gap. The key "config" is reserved (case-insensitively, in both
// levels) — LIAISELY_CONFIG is the path to this file, not a value it
// holds. The key "tokenFile" is reserved at the top level too: it is the
// file's secret home — a path to a file holding the token (the
// extension's law). The path resolves RELATIVE TO THE CONFIG FILE'S
// DIRECTORY (an absolute path is used as-is), the content is trimmed, and
// it backfills LIAISELY_TOKEN only when no higher source set it (a set
// LIAISELY_TOKEN, or the file's own "token" key backfilled by the generic
// mapping, wins). A named tokenFile that cannot be read — or reads empty
// — is a refusal, not a silent anonymous call: the config declares how
// this deployment authenticates, and a broken declaration is a fault to
// surface, never to swallow. A missing file is a silent no-op; an
// unparseable file (any shape that does not fit readConfigMap) warns on
// stderr and is ignored — a bad config file must never break a working
// env-only setup.
func loadConfigFile() error {
	path := configPath()
	if path == "" {
		return nil
	}
	m, envSection, err := readConfigMap(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liaisely: warning: ignoring unparseable config file", path)
		return nil
	}
	if m == nil {
		return nil
	}
	tokenFileRef := ""
	for key, v := range m {
		if v == "" || strings.EqualFold(key, "config") {
			continue
		}
		if strings.EqualFold(key, "tokenfile") {
			tokenFileRef = v // reserved: the secret home, never a var name
			continue
		}
		envName := "LIAISELY_" + strings.ToUpper(key)
		if os.Getenv(envName) == "" {
			os.Setenv(envName, v)
		}
	}
	for key, v := range envSection {
		if v == "" || strings.EqualFold(key, "config") {
			continue
		}
		if os.Getenv(key) == "" {
			os.Setenv(key, v)
		}
	}
	// The tokenFile law (above): last in the file's own precedence
	// (token > tokenFile), and behind any env source.
	if tokenFileRef != "" && os.Getenv("LIAISELY_TOKEN") == "" {
		ref := tokenFileRef
		if !filepath.IsAbs(ref) {
			ref = filepath.Join(filepath.Dir(path), ref)
		}
		b, err := os.ReadFile(ref)
		if err != nil {
			return model.New(model.CodeBadRequest, fmt.Sprintf("config file %s names tokenFile %q, which is not readable at %s — write the personal token there, or set LIAISELY_TOKEN (or the file's \"token\" key)", path, tokenFileRef, ref))
		}
		tok := strings.TrimSpace(string(b))
		if tok == "" {
			return model.New(model.CodeBadRequest, fmt.Sprintf("config file %s names tokenFile %q, which is empty at %s — write the personal token there, or set LIAISELY_TOKEN (or the file's \"token\" key)", path, tokenFileRef, ref))
		}
		os.Setenv("LIAISELY_TOKEN", tok)
	}
	return nil
}
