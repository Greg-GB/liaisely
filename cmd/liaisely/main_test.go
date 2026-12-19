// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"regexp"
	"runtime/debug"
	"testing"
)

// LIA-15 (updated by the usability audit, item 8; LIA-296 adds the release
// prefix; LIA-1149 adds the module-version step): the build identity
// resolves in one order — an explicit -ldflags stamp > the VCS revision from
// the Go buildinfo > the module version from the Go buildinfo (the
// go-install path) > "dev" — and a release tag (an explicit -X main.tag=…
// stamp, else the buildinfo's vcs.tag) prefixes the winning commit:
// v0.1.0+0123456789ab. The law is pinned
// against a stubbed buildinfo (deterministic under any `go test`
// invocation — the test binary's own VCS information depends on -buildvcs
// and on whether the checkout is tagged), plus a wiring check that the
// package-level `commit` was resolved by that same law at init.

// stubBuildInfo swaps readBuildInfo for a fixed buildinfo; the returned
// func restores the previous one.
func stubBuildInfo(t *testing.T, settings []debug.BuildSetting, ok bool) func() {
	t.Helper()
	old := readBuildInfo
	readBuildInfo = func() (*debug.BuildInfo, bool) {
		if !ok {
			return nil, false
		}
		return &debug.BuildInfo{Settings: settings}, true
	}
	return func() { readBuildInfo = old }
}

// stubBuildInfoMod is stubBuildInfo with a main-module version: the shape a
// module-zip build (`go install pkg@vX.Y.Z`) carries — no VCS settings, but
// the proxy-stamped module version (LIA-1149).
func stubBuildInfoMod(t *testing.T, settings []debug.BuildSetting,
	moduleVersion string, ok bool) func() {
	t.Helper()
	old := readBuildInfo
	readBuildInfo = func() (*debug.BuildInfo, bool) {
		if !ok {
			return nil, false
		}
		return &debug.BuildInfo{
			Main:     debug.Module{Path: "github.com/Greg-GB/liaisely", Version: moduleVersion},
			Settings: settings,
		}, true
	}
	return func() { readBuildInfo = old }
}

func TestIdentityResolution(t *testing.T) {
	const rev = "0123456789abcdef0123456789abcdef01234567"
	clean := []debug.BuildSetting{
		{Key: "vcs.revision", Value: rev},
		{Key: "vcs.modified", Value: "false"},
	}
	dirty := []debug.BuildSetting{
		{Key: "vcs.revision", Value: rev},
		{Key: "vcs.modified", Value: "true"},
	}
	tagged := append(append([]debug.BuildSetting{}, clean...),
		debug.BuildSetting{Key: "vcs.tag", Value: "v0.1.0"})
	taggedDirty := append(append([]debug.BuildSetting{}, dirty...),
		debug.BuildSetting{Key: "vcs.tag", Value: "v0.1.0"})

	stampTag := tag
	tag = ""
	defer func() { tag = stampTag }()
	old := readBuildInfo
	restored := stubBuildInfo(t, tagged, true)
	defer restored()

	// 1. An explicit stamp wins over the buildinfo revision. A stamp built
	//    from a tagged checkout carries that tag (a pinned release build);
	//    a stamp with no tag anywhere is bare.
	if got := identityFor("9f7ab09932a5"); got != "v0.1.0+9f7ab09932a5" {
		t.Fatalf("stamped on a tagged build: %q", got)
	}
	restored()
	restored = stubBuildInfo(t, clean, true)
	defer restored()
	if got := identityFor("9f7ab09932a5"); got != "9f7ab09932a5" {
		t.Fatalf("stamped, untagged: %q, want the bare stamp", got)
	}
	// An explicit tag stamp beats the buildinfo tag.
	tag = "v9.9.9"
	restored()
	restored = stubBuildInfo(t, tagged, true)
	defer restored()
	if got := identityFor("9f7ab09932a5"); got != "v9.9.9+9f7ab09932a5" {
		t.Fatalf("stamped tag: %q", got)
	}
	tag = ""

	// 2. VCS information present, untagged: the fallback is the revision
	//    in the stamp shape — 12 hex chars, "-dirty" suffixed when the
	//    build context was modified.
	restored()
	restored = stubBuildInfo(t, clean, true)
	defer restored()
	if got := identityFor(""); got != "0123456789ab" {
		t.Fatalf("clean VCS fallback: %q", got)
	}
	restored()
	restored = stubBuildInfo(t, dirty, true)
	defer restored()
	if got := identityFor(""); got != "0123456789ab-dirty" {
		t.Fatalf("dirty VCS fallback: %q", got)
	}
	if !regexp.MustCompile(`^[0-9a-f]{12}(-dirty)?$`).MatchString(buildinfoRevision()) {
		t.Fatalf("stamp shape: %q", buildinfoRevision())
	}

	// 3. VCS information present AND tagged: the release prefix, dirty
	//    suffix last.
	restored()
	restored = stubBuildInfo(t, tagged, true)
	defer restored()
	if got := identityFor(""); got != "v0.1.0+0123456789ab" {
		t.Fatalf("tagged VCS fallback: %q", got)
	}
	restored()
	restored = stubBuildInfo(t, taggedDirty, true)
	defer restored()
	if got := identityFor(""); got != "v0.1.0+0123456789ab-dirty" {
		t.Fatalf("tagged dirty VCS fallback: %q", got)
	}

	// 4. No VCS information at all: the "dev" fallback (no buildinfo means
	//    no tag either — a tag cannot outlive its commit).
	restored()
	restored = stubBuildInfo(t, nil, false)
	defer restored()
	if got := identityFor(""); got != "dev" {
		t.Fatalf("no-VCS fallback: %q, want %q", got, "dev")
	}

	// 5. Wiring: `commit` was resolved by the same law at init (the test
	//    build carries no -ldflags stamp).
	readBuildInfo = old
	if commit != identityFor("") {
		t.Fatalf("commit: %q, want identityFor(\"\") = %q",
			commit, identityFor(""))
	}
}

// LIA-1149: a module-zip build (`go install pkg@vX.Y.Z`) carries no VCS
// info — a zip has no .git — but the proxy stamps the module version into
// the buildinfo. That version is the identity of such a build: the binary
// reports it instead of "dev". A local "(devel)" build keeps the "dev"
// marker; a VCS revision still wins over the module version.
func TestIdentityModuleVersionFallback(t *testing.T) {
	stampTag := tag
	tag = ""
	defer func() { tag = stampTag }()

	// 1. No VCS info, module version present (the go-install path): the
	//    module version IS the identity.
	restored := stubBuildInfoMod(t, nil, "v0.4.0", true)
	defer restored()
	if got := identityFor(""); got != "v0.4.0" {
		t.Fatalf("module-version fallback: %q, want %q", got, "v0.4.0")
	}

	// A pseudo-version (an untagged commit through the proxy) is equally
	// valid an identity — verifiable, if verbose.
	restored()
	restored = stubBuildInfoMod(t, nil, "v0.4.1-0.20260101120000-abcdef123456", true)
	defer restored()
	if got := identityFor(""); got != "v0.4.1-0.20260101120000-abcdef123456" {
		t.Fatalf("pseudo-version fallback: %q", got)
	}

	// 2. "(devel)" — a local directory build with no VCS: "dev" stands.
	restored()
	restored = stubBuildInfoMod(t, nil, "(devel)", true)
	defer restored()
	if got := identityFor(""); got != "dev" {
		t.Fatalf("(devel) must stay dev: %q", got)
	}

	// 3. A VCS revision wins over the module version (a repo build knows
	//    its commit; the module version is the weaker identity).
	const rev = "0123456789abcdef0123456789abcdef01234567"
	restored()
	restored = stubBuildInfoMod(t, []debug.BuildSetting{
		{Key: "vcs.revision", Value: rev},
		{Key: "vcs.modified", Value: "false"},
	}, "v0.4.0", true)
	defer restored()
	if got := identityFor(""); got != "0123456789ab" {
		t.Fatalf("revision must win over module version: %q", got)
	}

	// 4. An explicit stamp still wins over everything.
	restored()
	restored = stubBuildInfoMod(t, nil, "v0.4.0", true)
	defer restored()
	if got := identityFor("9f7ab09932a5"); got != "9f7ab09932a5" {
		t.Fatalf("stamp must win: %q", got)
	}

	// 5. No buildinfo at all: "dev" (unchanged law).
	restored()
	restored = stubBuildInfoMod(t, nil, "", false)
	defer restored()
	if got := identityFor(""); got != "dev" {
		t.Fatalf("no buildinfo: %q, want %q", got, "dev")
	}
}
