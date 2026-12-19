// SPDX-License-Identifier: AGPL-3.0-only

// Command liaisely is the agent-first kanban board.
//
// One static binary, several front doors:
//
//	liaisely serve    — board server (REST + MCP streamable-HTTP + A2A)  [M2]
//	liaisely mcp      — stdio MCP host (local DB or remote via URL)     [M2]
//	liaisely <cmd>    — CLI substrate (init, board, task, claim, done,
//	                      watch, log, who, export)
//
// The CLI (this file's only door until M2) runs the engine in-process on a
// local SQLite file, so a single machine can use the full board with no
// server. See internal/cli for the command surface and exit codes.
package main

import (
	"os"
	"runtime/debug"

	"github.com/Greg-GB/liaisely/internal/cli"
)

// commit is the binary's build identity: the source commit (12-char short
// SHA, "-dirty" suffixed when the build context was dirty), reported by
// every face — /healthz, the A2A card, the MCP face,
// `liaisely version` — so "which binary is running?" is one read away on
// any face (LIA-15). A build that came from a release carries the semver
// tag as a prefix: v0.1.0+473ae5a12345 (the tag from an explicit
// -X main.tag=… stamp, else the Go buildinfo's vcs.tag when the toolchain
// stamps one — Go 1.26 does not stamp vcs.tag on main-module builds, so
// release CI stamps it explicitly). An untagged build is the bare
// commit; a build with no VCS information at all is "dev".
//
// Resolution order (init):
//  1. an explicit -ldflags stamp (-X main.commit=…) wins — the pinned/CI
//     build's identity;
//  2. else the VCS revision from the Go buildinfo — a plain `go build`
//     inside the repo reports its own HEAD, not "dev";
//  3. else the module version from the Go buildinfo — a module-zip build
//     (`go install pkg@vX.Y.Z`) carries no VCS info, but the proxy stamps
//     the module version into the buildinfo, and that version is the
//     identity of such a build (LIA-1149);
//  4. else "dev" — the marker of a binary you cannot verify (a build with
//     no VCS information and no module version at all).
var commit string

// tag is the semver release this build came from: the -X main.tag=… stamp
// (release CI, pinned build) wins, else the vcs.tag from the Go buildinfo
// (stamped by the toolchain on some builds; not stamped on main-module
// builds as of Go 1.26). "" when the build is not a release.
var tag string

// readBuildInfo is the buildinfo source (test-replaceable).
var readBuildInfo = debug.ReadBuildInfo

func init() {
	if commit == "" {
		commit = identityFor("")
	}
}

// buildinfoRevision is the binary's own VCS stamp, shaped to the stamp
// convention: the full revision truncated to 12 hex chars, "-dirty"
// suffixed when the build context was modified (vcs.modified). "" when
// the buildinfo carries no VCS information (or is absent).
func buildinfoRevision() string {
	bi, ok := readBuildInfo()
	if !ok || bi == nil {
		return ""
	}
	var rev, modified string
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if rev == "" {
		return ""
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if modified == "true" {
		rev += "-dirty"
	}
	return rev
}

// versionPrefix is the release prefix: "<tag>+" when this build came from
// a release (an explicit stamp, else the buildinfo tag), "" otherwise.
func versionPrefix() string {
	t := tag
	if t == "" {
		t = buildinfoTag()
	}
	if t == "" {
		return ""
	}
	return t + "+"
}

// buildinfoTag is the tag the buildinfo carries ("" when absent): present
// when the built commit is a tagged commit.
func buildinfoTag() string {
	bi, ok := readBuildInfo()
	if !ok || bi == nil {
		return ""
	}
	for _, s := range bi.Settings {
		if s.Key == "vcs.tag" {
			return s.Value
		}
	}
	return ""
}

// buildinfoModuleVersion is the version the buildinfo records for the main
// module. A module-zip build (`go install pkg@vX.Y.Z`) carries no VCS info —
// a zip has no .git — but the proxy stamps the module version into the
// buildinfo, and that version IS the identity of such a build: verifiable
// (the proxy serves the same bytes for the same version), never "dev".
// "(devel)" (a local directory build) and an absent buildinfo give "".
func buildinfoModuleVersion() string {
	bi, ok := readBuildInfo()
	if !ok || bi == nil {
		return ""
	}
	v := bi.Main.Version
	if v == "" || v == "(devel)" {
		return ""
	}
	return v
}

// identityFor is the precedence law: an explicit stamp wins over the
// buildinfo, which wins over "dev"; a release tag (stamped or from the
// buildinfo) prefixes whichever commit wins. Within the buildinfo, the VCS
// revision wins over the module version (a repo build knows its commit;
// a module-zip build knows only its proxy version).
func identityFor(stamped string) string {
	commitID := ""
	if stamped != "" {
		commitID = stamped
	} else if rev := buildinfoRevision(); rev != "" {
		commitID = rev
	} else if mv := buildinfoModuleVersion(); mv != "" {
		commitID = mv
	}
	if commitID == "" {
		return "dev"
	}
	return versionPrefix() + commitID
}

func main() {
	os.Exit(cli.Main(commit))
}
