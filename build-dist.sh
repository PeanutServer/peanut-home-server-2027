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

VER="$(sed -n 's/.*return "\([0-9][0-9.]*\)".*/\1/p' internal/config/config.go | head -1)"
[ -n "$VER" ] || { echo "could not read the version from internal/config/config.go"; exit 1; }

# Client packages for the /nut/ portal. They are embedded into peanutd
# below (go:embed nutdist in internal/api/nut.go), so they must exist
# BEFORE the daemon builds.
NUT="internal/api/nutdist"
WORK="$(mktemp -d)"
mkdir -p "$NUT"
rm -f "$NUT/peanut.exe" "$NUT/peanut-amd64" "$NUT/peanut-arm64" "$NUT"/*.deb "$NUT"/*.rpm
echo "building client artifacts ($VER)..."
CGO_ENABLED=0 GOOS=windows GOARCH=386 go build -trimpath -ldflags "$LDFLAGS" -o "$NUT/peanut.exe" ./cmd/peanut
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$LDFLAGS" -o "$WORK/peanut-amd64" ./cmd/peanut
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "$LDFLAGS" -o "$WORK/peanut-arm64" ./cmd/peanut

# Debian-family packages (.deb): one per architecture; both install
# the client into /usr/bin/peanut. The files keep FIXED names inside
# nutdist (peanut-amd64.deb / peanut-arm64.deb) because internal/api's
# embed map resolves them by name; the version lives in the package
# metadata and in the download filename the portal sets.
for arch in amd64 arm64; do
  stage="$(mktemp -d)"
  mkdir -p "$stage/DEBIAN" "$stage/usr/bin"
  install -m 755 "$WORK/peanut-$arch" "$stage/usr/bin/peanut"
  cat > "$stage/DEBIAN/control" <<EOF
Package: peanut
Version: $VER
Section: utils
Priority: optional
Architecture: $arch
Maintainer: Peanut Home Server <peanut@localhost>
Installed-Size: $(( $(stat -c%s "$WORK/peanut-$arch") / 1024 ))
Description: Peanut Home Server client
 Back this machine up into a Peanut Shell. Run "peanut" to enroll.
EOF
  dpkg-deb --build --root-owner-group "$stage" "$NUT/peanut-$arch.deb" >/dev/null
  rm -rf "$stage"
done

# Red Hat-family package (.rpm): the same client, x86_64.
rt="$(mktemp -d)"
mkdir -p "$rt/BUILD" "$rt/RPMS" "$rt/SOURCES" "$rt/SPECS" "$rt/BUILDROOT"
install -m 755 "$WORK/peanut-amd64" "$rt/SOURCES/peanut"
cat > "$rt/SPECS/peanut.spec" <<EOF
Name:           peanut
Version:        $VER
Release:        1
Summary:        Peanut Home Server client
License:        Proprietary
BuildArch:      x86_64

%description
Back this machine up into a Peanut Shell. Run "peanut" to enroll.

%install
mkdir -p %{buildroot}/usr/bin
install -m 755 %{_sourcedir}/peanut %{buildroot}/usr/bin/peanut

%files
/usr/bin/peanut
EOF
# _dbpath keeps rpmbuild off the root-owned /var/lib/rpm, which a
# non-root build machine cannot write.
rpmbuild --define "_topdir $rt" --define "_dbpath $rt/db" --target x86_64 -bb "$rt/SPECS/peanut.spec" >/dev/null
cp "$rt/RPMS/x86_64/peanut-$VER-1.x86_64.rpm" "$NUT/peanut.rpm"
rm -rf "$rt" "$WORK"
ls -la "$NUT"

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
