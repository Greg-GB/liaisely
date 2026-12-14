#!/usr/bin/env bash
# bump-version.sh — sync every version carrier to one release version.
#
# The Go binary takes its version from the git tag (-X main.tag, stamped by
# release.yml); nothing in the tree carries it there. The faces DO carry their
# own version field: web, pi and opencode-plugin (package.json + package-lock.json)
# and the hermes plugin (plugin.yaml + pyproject.toml). Those drift silently —
# v0.1.1 and v0.1.2 shipped while every carrier still said 0.1.0. This script
# is the one command that moves them together; docs/version_sync_test.go is the
# guard that turns any future drift into a red bar.
#
# Usage: ./bump-version.sh 0.1.3   (a leading v is accepted and dropped)
# Flow:  run it on a branch, PR it, merge, THEN cut the tag (a release is a
#        tag on main — AGENTS.md "How changes ship").
set -euo pipefail
cd "$(dirname "$0")"

V="${1:?usage: ./bump-version.sh <version>}"
V="${V#v}"

FILES=(
  web/package.json
  web/package-lock.json
  pi/package.json
  pi/package-lock.json
  opencode-plugin/package.json
  opencode-plugin/package-lock.json
)

python3 - "$V" "${FILES[@]}" <<'EOF'
import re, sys

v = sys.argv[1]
files = sys.argv[2:]

# The root "name" line is immediately followed by the root "version" line in
# both package.json and lockfileVersion-3 locks (root + the "" package entry).
# Anchoring on the name keeps dependency versions untouched.
json_pat = re.compile(r'("name": "liaisely[^"]*",\n(\s*)"version": ")[^"]+(")')

changed = []
for f in files:
    s = open(f).read()
    new, n = json_pat.subn(lambda m: m.group(1) + v + m.group(3), s)
    if n == 0:
        sys.exit(f"{f}: no root version field found — carrier moved?")
    if new != s:
        open(f, "w").write(new)
        changed.append(f)

yaml_f, toml_f = "hermes/plugin.yaml", "hermes/pyproject.toml"
s = open(yaml_f).read()
new, n = re.subn(r"(?m)^version:\s*\S+", f"version: {v}", s)
if n == 0:
    sys.exit(f"{yaml_f}: no version line found")
if new != s:
    open(yaml_f, "w").write(new)
    changed.append(yaml_f)

s = open(toml_f).read()
new, n = re.subn(r'(?m)^version\s*=\s*"[^"]+"', f'version = "{v}"', s)
if n == 0:
    sys.exit(f"{toml_f}: no version field found")
if new != s:
    open(toml_f, "w").write(new)
    changed.append(toml_f)

print(f"bumped {len(changed)} carrier files to {v}:")
for f in changed:
    print(f"  {f}")
EOF

git diff --stat 2>/dev/null || true
echo "now: branch, PR, merge, then tag v$V"
