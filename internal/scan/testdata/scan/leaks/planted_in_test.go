// SPDX-License-Identifier: AGPL-3.0-only

package scan_test

// The _test.go allowance covers the high-entropy class only: a real
// key shape in a test file is still a leak, so this planted access
// key MUST be detected.
const plantedKey = "AKIAQRAAAAAAAAAAAA22"
