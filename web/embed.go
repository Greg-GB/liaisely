// SPDX-License-Identifier: AGPL-3.0-only

// Package web embeds the board page client's build artifacts (M12,
// LIA-154). The committed dist/ is what the binary serves: the Go
// build never touches node, and the CI web job (npm ci, typecheck,
// test, build, dist drift-check) keeps the committed artifact
// reproducible from src/.
package web

import (
	"embed"
)

//go:embed dist
var Assets embed.FS
