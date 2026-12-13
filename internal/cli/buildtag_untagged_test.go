// SPDX-License-Identifier: AGPL-3.0-only

//go:build !dispatch

// buildtag_untagged_test.go — the untagged half of TestMain's
// tag-aware build marker (the tagged twin is buildtag_dispatch_test.go):
// it records the build tags the black-box binary is built with, so a
// tagged suite tests a tagged binary and an untagged suite tests an
// untagged one — the same mutually-exclusive-by-construction idiom as
// the dispatch verb's stub split.
package cli_test

// buildTags is the tag set TestMain passes to the black-box binary
// build (empty: the default serve/mcp front doors).
const buildTags = ""
