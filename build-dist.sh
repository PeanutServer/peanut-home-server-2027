#!/usr/bin/env bash
# Build the self-contained static binaries that ship in dist/.
#
# These are what install.sh installs on a machine with no Go and no internet:
# pure-Go (modernc sqlite), CGO disabled, so each binary is fully static and
# runs on any stock Linux. Re-run this and commit dist/ whenever the code
# changes, so a fresh clone is installable offline.
#
# Output: dist/linux-<arch>/{peanutd,peanut,poolctl}
set -euo pipefail
cd "$(dirname "$0")"

# Same no-HOME guard install.sh carries: s6/cron environments have no
# HOME, and set -u would kill the script on the PATH line below.
if [ -z "${HOME:-}" ]; then
  HOME="$(getent passwd "$(id -u)" 2>/dev/null | cut -d: -f6)"
fi
export HOME="${HOME:-/root}"

command -v go &>/dev/null || PATH="$PATH:/usr/local/go/bin:$HOME/go/bin"
[ -n "$(command -v go)" ] || { echo "go not found - install Go 1.27+ first"; exit 1; }

MOD="$(sed -n 's/^module //p' go.mod | head -1)"
GIT_SHA="$(git rev-parse --short HEAD 2>/dev/null || echo unknown)"
BUILD_DIR="$(pwd)"
LDFLAGS="-s -w -X $MOD/internal/config.buildCommit=$GIT_SHA -X \"$MOD/internal/config.buildDir=$BUILD_DIR\""

for arch in amd64 arm64; do
  out="dist/linux-$arch"
  mkdir -p "$out"
  echo "building linux/$arch (commit $GIT_SHA)..."
  for cmd in peanutd peanut poolctl; do
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags "$LDFLAGS" -o "$out/$cmd" "./cmd/$cmd"
  done
done

echo
echo "built:"
ls -la dist/linux-amd64 dist/linux-arm64
echo
echo "static check (peanutd):"
ldd dist/linux-amd64/peanutd 2>&1 | head -1
