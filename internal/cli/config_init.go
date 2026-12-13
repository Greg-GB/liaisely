// SPDX-License-Identifier: AGPL-3.0-only

// config_init.go — the `liaisely config init` command (M13, LIA-325):
//
//	liaisely config init
//
// Dumps the current effective setup into the config file, closing the
// read-only backfill loop: the operator with a working env setup (the
// normal configuration) runs it explicitly, and the current effective
// values land in the file. Writing the token to disk is the operator's
// explicit act — a verb the operator typed, not an ambient behavior.
//
// The target is configPath() ($LIAISELY_CONFIG, else the XDG path). The
// content is the reverse of the reader's generic mapping (config.go):
// every SET LIAISELY_* var (except the reserved LIAISELY_CONFIG, which
// names the path) becomes a top-level lowercase key; LLM_BASE_URL and
// LLM_MODEL (verbatim) go into the "env" section. No whitelist — the
// generic mapping is self-maintaining, as in the reader. Empty values
// are omitted.
//
// v1 is no-overwrite: an existing file is a named error (no --force).
// The file is written 0600 (it may carry a token). stdout carries the
// path and the key count — a value never appears.
package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
)

func (a *App) cmdConfig(args []string) int {
	if len(args) == 0 {
		return a.usageFail("config: need a subcommand (init)")
	}
	switch args[0] {
	case "help", "--help", "-h":
		return a.routerHelp()
	case "init":
		return a.cmdConfigInit(args[1:])
	default:
		return a.usageFail("config: unknown subcommand %q (want init)", args[0])
	}
}

// configInitOut is the machine surface: the path written and the number
// of keys in the file. A value never appears.
type configInitOut struct {
	Path string `json:"path"`
	Keys int    `json:"keys"`
}

// cmdConfigInit — `config init`: write the current effective values
// into the config file (the explicit act; see the file doc).
func (a *App) cmdConfigInit(args []string) int {
	if len(args) != 0 {
		return a.usageFail("config init: takes no arguments")
	}
	path := configPath()
	if path == "" {
		return a.fail(model.New(model.CodeInternal,
			"config init: cannot resolve the config path (no $LIAISELY_CONFIG and no user config dir)"))
	}
	if _, err := os.Stat(path); err == nil {
		return a.fail(model.New(model.CodeBadRequest,
			"config init: "+path+" already exists: a second init would overwrite an operator-maintained file (v1 has no --force)"))
	}
	top, envSec := collectEffective()
	if len(top) == 0 && len(envSec) == 0 {
		return a.fail(model.New(model.CodeBadRequest,
			"config init: no effective values to write (no LIAISELY_* var, LLM_BASE_URL or LLM_MODEL is set): see docs/configuration.md (\"The config file\") for the shape"))
	}
	raw := make(map[string]any, len(top)+1)
	for k, v := range top {
		raw[k] = v
	}
	if len(envSec) > 0 {
		raw["env"] = envSec
	}
	b, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return a.fail(err)
	}
	b = append(b, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return a.fail(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return a.fail(err)
	}
	return a.emit(configInitOut{Path: path, Keys: len(top) + len(envSec)})
}

// collectEffective is the reverse of loadConfigFile's mapping: every SET
// LIAISELY_* var (except the reserved LIAISELY_CONFIG, which names the
// path) becomes a top-level lowercase key; LLM_BASE_URL / LLM_MODEL
// (verbatim) go into the "env" section. Empty values are omitted. No
// whitelist — the generic mapping is self-maintaining, as in the reader.
func collectEffective() (top, envSec map[string]string) {
	top = make(map[string]string)
	envSec = make(map[string]string)
	for _, kv := range os.Environ() {
		name, val, ok := strings.Cut(kv, "=")
		if !ok || val == "" {
			continue
		}
		switch {
		case name == "LIAISELY_CONFIG":
			// reserved: it names the path, it is not a value
		case strings.HasPrefix(name, "LIAISELY_") && len(name) > len("LIAISELY_"):
			top[strings.ToLower(name[len("LIAISELY_"):])] = val
		case name == "LLM_BASE_URL" || name == "LLM_MODEL":
			envSec[name] = val
		}
	}
	return top, envSec
}
