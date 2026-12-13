// SPDX-License-Identifier: AGPL-3.0-only

//go:build !dispatch

// dispatch_stub.go — the untagged half of the dispatch verb's tag split.
// The dispatcher is a host-side power mode, frozen from the product
// shape (docs/product-direction.md): the default build (the serve/mcp
// front doors) compiles this stub instead of dispatch.go, and the
// command table's dispatch case refuses with the build instruction
// rather than a silent unknown-verb. The tagged build (go build -tags
// dispatch, the Dockerfile's) compiles dispatch.go with the real
// command; the two files are mutually exclusive by construction.
package cli

// dispatchHandler is the untagged answer: no dispatch verb in this
// binary.
func (a *App) dispatchHandler() (func([]string) int, bool) {
	return nil, false
}
