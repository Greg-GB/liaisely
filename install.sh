#!/bin/sh
# install.sh — the Liaisely one-liner installer (LIA-467).
#
#   curl -fsSL https://raw.githubusercontent.com/Greg-GB/liaisely/main/install.sh | sh
#
# Installs the release binary for your platform into a PATH directory
# (default /usr/local/bin, override with LIAISELY_INSTALL_DIR), after
# verifying it against the release's published sha256SUMS — the checksum
# is checked BEFORE anything is installed; a mismatch aborts.
#
#   latest release:  ... | sh
#   pinned version:  ... | sh -s -- v0.1.0      (or LIAISELY_VERSION=v0.1.0)
#
# Plain POSIX sh (dash, ash, busybox, bash, zsh, ksh93): no runtime
# dependencies beyond curl or wget and a sha256 tool (sha256sum or
# shasum). Supported platforms are the release matrix minus windows:
#
# linux and darwin, amd64 and arm64 (release.yml cross-compiles the
# assets as liaisely_<os>_<arch>).
set -eu

REPO="Greg-GB/liaisely"
VERSION="${LIAISELY_VERSION:-${1:-}}"
INSTALL_DIR="${LIAISELY_INSTALL_DIR:-/usr/local/bin}"

fail() {
  echo "install.sh: $*" >&2
  exit 1
}

# download URL DEST — curl first, wget as the fallback.
download() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 2 -o "$2" "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$2" "$1"
  else
    fail "need curl or wget to download the release"
  fi
}

# --- platform -------------------------------------------------------------
os=$(uname -s | tr A-Z a-z)
case $os in
linux | darwin) ;;
*) fail "unsupported OS '$os' (the release matrix is linux and darwin)" ;;
esac
arch=$(uname -m)
case $arch in
x86_64 | amd64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) fail "unsupported architecture '$arch' (the release matrix is amd64 and arm64)" ;;
esac

# --- release resolution ---------------------------------------------------
tmp=$(mktemp -d) || exit 1
trap 'rm -rf "$tmp"' EXIT INT TERM

# A pinned version may omit the leading v (the tags carry it).
case $VERSION in
[!v]*) [ -n "$VERSION" ] && VERSION="v$VERSION" ;;
esac
if [ -z "$VERSION" ]; then
  # The latest release tag: the unauthenticated API (the repo's rate
  # limit is generous for an install), the machine JSON read by sed —
  # no dependency on JSON tools. The /releases/latest page (which the
  # download helper follows the redirect of) is the fallback.
  if download "https://api.github.com/repos/$REPO/releases/latest" "$tmp/latest.json" 2>/dev/null; then
    VERSION=$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$tmp/latest.json" | head -n 1)
  fi
  if [ -z "$VERSION" ]; then
    download "https://github.com/$REPO/releases/latest" "$tmp/latest.html" \
        || fail "could not reach $REPO (api.github.com and github.com both failed)"
    VERSION=$(sed -n 's|.*releases/download/\([^/"< ]*\).*|\1|p' "$tmp/latest.html" | head -n 1)
  fi
  [ -n "$VERSION" ] || fail "could not resolve the latest release of $REPO"
fi

asset="liaisely_${os}_${arch}"
base="https://github.com/$REPO/releases/download/$VERSION"

# --- download + verify (before anything touches the system) ---------------
download "$base/$asset" "$tmp/$asset"
download "$base/sha256SUMS" "$tmp/sha256SUMS"

want=$(awk -v a="$asset" '($2 == a || $2 == "*" a) { print $1; exit }' "$tmp/sha256SUMS")
[ -n "$want" ] || fail "no sha256 entry for $asset in sha256SUMS — not installing"
if command -v sha256sum >/dev/null 2>&1; then
  got=$(sha256sum "$tmp/$asset" | awk '{print $1}')
elif command -v shasum >/dev/null 2>&1; then
  got=$(shasum -a 256 "$tmp/$asset" | awk '{print $1}')
else
  fail "need sha256sum or shasum to verify the download — not installing"
fi
if [ "$want" != "$got" ]; then
  fail "checksum MISMATCH for $asset (want $want, got $got) — aborting"
fi

# --- install ----------------------------------------------------------------
if [ -d "$INSTALL_DIR" ] && [ -w "$INSTALL_DIR" ]; then
  cp "$tmp/$asset" "$INSTALL_DIR/liaisely"
  chmod 755 "$INSTALL_DIR/liaisely"
elif command -v sudo >/dev/null 2>&1; then
  sudo install -m 755 "$tmp/$asset" "$INSTALL_DIR/liaisely"
else
  fail "$INSTALL_DIR is not writable and sudo is not available — rerun with LIAISELY_INSTALL_DIR set to a PATH directory you can write"
fi

echo "installed $INSTALL_DIR/liaisely ($VERSION, $os/$arch, sha256 verified)"
"$INSTALL_DIR/liaisely" version
