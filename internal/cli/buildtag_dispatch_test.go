// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// buildtag_dispatch_test.go — the tagged half of TestMain's
// tag-aware build marker (the untagged twin is
// buildtag_untagged_test.go): the black-box binary the dispatcher
// suite tests must carry the dispatch tag, or the suite would be
// asserting a tagged contract against an untagged binary.
package cli_test

// buildTags is the tag set TestMain passes to the black-box binary
// build (the dispatch tag: the host-side power mode).
const buildTags = "dispatch"
