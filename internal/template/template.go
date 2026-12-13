// SPDX-License-Identifier: AGPL-3.0-only

// template.go — task templates (LIA-250): the skeleton data a task
// create --template <name> fills — the CLI's `task add` (the face-level
// fill) and the service face (M13, LIA-457: the engine's CreateTask
// resolves the same lookup). The template is data, not code (the
// workflows-as-data precedent): a JSON file validated on load — an
// ill-shaped file is a validation error, never a silent default.
package template

import (
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

//go:embed templates/*.json
var templateFS embed.FS

// Template is the data shape of a task template: the skeleton fields
// `task add --template <name>` fills — an optional title, an optional
// description (the skeleton with the acceptance-criteria section
// pre-written), and optional labels.
type Template struct {
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Labels      []string `json:"labels"`
}

// ParseTemplate validates the file bytes against the shape law: a JSON
// object; "title" and "description" are strings (or absent); "labels" is
// an array of strings (or absent); any other top-level value — an unknown
// key, a wrong type, a non-string element — is refused. The law is the
// workflow-JSON precedent (U16): the file is operator data, and a bad
// file must not seed a silently-wrong task.
func ParseTemplate(b []byte) (*Template, error) {
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("template is not a JSON object: %v", err)
	}
	t := &Template{}
	for k, v := range raw {
		switch k {
		case "title", "description":
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("template %q is not a string", k)
			}
			if k == "title" {
				t.Title = s
			} else {
				t.Description = s
			}
		case "labels":
			arr, ok := v.([]any)
			if !ok {
				return nil, fmt.Errorf("template \"labels\" is not an array of strings")
			}
			for _, e := range arr {
				s, ok := e.(string)
				if !ok {
					return nil, fmt.Errorf("template \"labels\" element is not a string")
				}
				t.Labels = append(t.Labels, s)
			}
		default:
			return nil, fmt.Errorf("template key %q is unknown (title, description, labels only)", k)
		}
	}
	return t, nil
}

// validTemplateName: the name becomes a file name (<name>.json) —
// lowercase letters, digits, '-' and '_', no separators, no case tricks
// (a path separator or a ".." would be a traversal).
func validTemplateName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z':
		case i > 0 && r >= '0' && r <= '9':
		case r == '-' || r == '_':
		default:
			return false
		}
	}
	return true
}

// boardTemplateDir is the per-board template directory — the config-dir
// lookup law (the config.json precedent, docs/configuration.md "The
// config file"): the user config dir, and the working directory is
// never consulted:
//
//	<UserConfigDir>/liaisely/boards/<board>/templates
//
// "" when the platform config dir cannot be resolved.
func boardTemplateDir(board string) string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "liaisely", "boards", board, "templates")
}

// Resolve resolves the template named name for the board:
//
//  1. $LIAISELY_TEMPLATE_DIR/<name>.json — the operator directory (the
//     env is the operator config transport, as elsewhere); a directory
//     that does not hold the file falls through (a set dir does not
//     promise every template lives there);
//  2. the per-board directory (boardTemplateDir) — the board-level
//     operator config;
//  3. the built-ins embedded in the binary (bug, feature, docs, review) —
//     the init --demo precedent: they ship in the binary, no new deps.
//
// An unknown name, an invalid name, or an ill-shaped file is a validation
// error (the caller maps it to BAD_REQUEST).
func Resolve(board, name string) (*Template, error) {
	if !validTemplateName(name) {
		return nil, fmt.Errorf("template name %q is invalid (lowercase letters, digits, - and _; no separators)", name)
	}
	file := name + ".json"
	if dir := os.Getenv("LIAISELY_TEMPLATE_DIR"); dir != "" {
		if b, err := os.ReadFile(filepath.Join(dir, file)); err == nil {
			return ParseTemplate(b)
		}
	}
	if dir := boardTemplateDir(board); dir != "" {
		if b, err := os.ReadFile(filepath.Join(dir, file)); err == nil {
			return ParseTemplate(b)
		}
	}
	b, err := templateFS.ReadFile("templates/" + file)
	if err != nil {
		return nil, fmt.Errorf("unknown template %q (built-ins: bug, feature, docs, review)", name)
	}
	return ParseTemplate(b)
}
