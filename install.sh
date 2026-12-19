#!/bin/sh
# Canonical install script for liaisely — the agent-first task board.
# Hosted mirror: https://byram.ai/install/liaisely (keep the two in sync;
# this repo copy is the source of truth).
#   curl -fsSL https://raw.githubusercontent.com/Greg-GB/liaisely/main/install.sh | sh
# env knobs: LIAISELY_VERSION (default: latest) · PREFIX (default: ~/.local)
# Primary path: prebuilt binary from GitHub Releases, sha256-verified
# (latest redirect or a pinned vTag). Fallback: go install from the public
# Go module (needs Go 1.26+ on PATH; stamps as "dev" — the release binary
# stamps the real version).
set -eu
V="${LIAISELY_VERSION:-latest}"
PREFIX="${PREFIX:-$HOME/.local}"

os=""
case "$(uname -s)" in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  MINGW*|MSYS*|CYGWIN*) os=windows ;;
esac
arch=""
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
esac

hash256() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"; else shasum -a 256 "$1"; fi
}

if [ -n "$os" ] && [ -n "$arch" ]; then
  ext=""
  if [ "$os" = windows ]; then ext=".exe"; fi
  if [ "$V" = latest ]; then
    base="https://github.com/Greg-GB/liaisely/releases/latest/download"
  else
    base="https://github.com/Greg-GB/liaisely/releases/download/${V}"
  fi
  name="liaisely_${os}_${arch}${ext}"
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  if curl -fsSL -o "$tmp/$name" "$base/$name" && curl -fsSL -o "$tmp/SUMS" "$base/sha256SUMS"; then
    want="$(grep -E "(^| )${name}$" "$tmp/SUMS" | awk '{print $1}')"
    got="$(hash256 "$tmp/$name" | awk '{print $1}')"
    if [ -n "$want" ] && [ "$want" = "$got" ]; then
      mkdir -p "$PREFIX/bin"
      cp "$tmp/$name" "$PREFIX/bin/liaisely"
      chmod 0755 "$PREFIX/bin/liaisely"
      echo "liaisely: installed from GitHub Releases (sha256 verified) to $PREFIX/bin/liaisely"
      exit 0
    fi
    echo "liaisely: checksum missing or mismatched for $name — falling back to go install" >&2
  else
    echo "liaisely: no release asset for $name at $base — falling back to go install" >&2
  fi
fi

command -v go >/dev/null 2>&1 || {
  echo "liaisely: needs curl with GitHub Releases access, or Go 1.26+ on PATH" >&2
  exit 1
}
go install "github.com/Greg-GB/liaisely/cmd/liaisely@${V}"
mkdir -p "$PREFIX/bin"
ln -sf "$(go env GOPATH)/bin/liaisely" "$PREFIX/bin/liaisely"
echo "liaisely: installed to $PREFIX/bin/liaisely via go install (make sure $PREFIX/bin is on PATH)"