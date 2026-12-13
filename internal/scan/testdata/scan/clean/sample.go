// SPDX-License-Identifier: AGPL-3.0-only

package example

// A clean Go file: the shapes the scanner must NOT fire on. The
// build self-stamps from the VCS (a 12-char short SHA, -dirty
// suffixed when the tree is dirty); "dev" when the buildinfo carries
// no VCS information at all. Loopback is fine: http://127.0.0.1:8790/healthz
const stampShape = "da20d20bb617" // a shape sample, not a real stamp

var placeholder = "<generated token>"

func serve(addr string) string { return addr }
