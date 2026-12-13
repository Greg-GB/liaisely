// SPDX-License-Identifier: AGPL-3.0-only

// scope.go — declared-scope validation (M11, LIA-127,
// docs/llm-surfaces.md §2 fear 3): the engine's write gate for the
// task's `paths` field.
//
// The law lives in internal/scope (the glob shape, the protected trio,
// and the check CI runs over a PR's changed files); this file is where
// the declaration meets the engine: validated at creation and patch
// time, so a board read never shows a declaration the check could not
// evaluate. The write-time law (internal/scope.Validate):
//
//   - a glob is a non-empty, whitespace-free, repo-relative string with
//     no .. segment; the Scope: line (the carry to CI) is
//     space-separated, so a glob containing whitespace would be
//     uncarryable;
//   - no duplicates (the declaration is a set);
//   - no glob may match the protected trio (go.mod, go.sum,
//     openapi.json) — the trio is in NO task's scope (autonomy §2 fear
//     3), so a declaration covering one is refused here rather than
//     trusted to the check.
package logic

import (
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/scope"
)

// ValidatePaths rejects a malformed declared scope (the law:
// internal/scope.Validate, the canonical error wrapped). Nil is valid:
// an empty declaration is the default scope (the whole repo minus the
// protected trio).
func ValidatePaths(paths []string) error {
	if err := scope.Validate(paths); err != nil {
		return model.BadRequest(err.Error())
	}
	return nil
}
