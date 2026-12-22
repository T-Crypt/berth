#!/usr/bin/env bash
# Copyright 2026 Trevin Tindall (T-Crypt)
# SPDX-License-Identifier: Apache-2.0

# Build the packages and the image from this tree, install each amd64 package
# in a clean container and run berth in it. CI runs this on a pull request, and
# you can run it too: it needs Go and Docker on an amd64 machine, publishes
# nothing, and removes the containers and the images it built.
#
#   contrib/packaging/check.sh [DIST]
#
# DIST keeps the artifacts; without it they go to a temporary directory.
set -euo pipefail
cd "$(dirname "$0")/../.."

VERSION=0.0.0-check.1
TAG=berth-check:$$
TMP=$(mktemp -d)
trap 'docker image rm -f "$TAG-amd64" "$TAG-arm64" >/dev/null 2>&1 || true; rm -rf "$TMP"' EXIT
DIST=${1:-$TMP}
mkdir -p "$DIST"
DIST=$(cd "$DIST" && pwd)

step() { printf '\n== %s\n' "$*"; }

step "binaries and packages"
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath \
    -ldflags "-s -w -X main.version=$VERSION" -o "$DIST/berth-linux-$arch" ./cmd/berth
done
contrib/packaging/packages.sh "$VERSION" "$DIST"

# in_container IMAGE INSTALL OWNER installs the package in a clean container,
# then checks the files, the version and that nothing enabled a unit.
in_container() {
  step "$1"
  docker run --rm -v "$DIST:/dist:ro" "$1" sh -euc "
    $2
    berth version | grep -F '$VERSION'
    $3
    for unit in berthd berth-gateway berth-harbor berth-notify; do
      grep -H '^ExecStart=/usr/bin/berth ' /usr/lib/systemd/user/\$unit.service
    done
    ls /usr/share/licenses/berth/LICENSE /usr/share/licenses/berth/NOTICE /usr/share/licenses/berth/THIRD_PARTY_NOTICES
    test -z \"\$(find /etc/systemd/user -name 'berth*' 2>/dev/null)\""
}
in_container debian:13-slim 'dpkg -i /dist/berth-linux-amd64.deb' 'dpkg-query --search /usr/bin/berth'
# rpm -i on Fedora 45 refuses a package with no signature; dnf installs a local file.
in_container fedora:latest "dnf install -y --disablerepo='*' /dist/berth-linux-amd64.rpm" 'rpm -qf /usr/bin/berth'
in_container archlinux:latest 'pacman -U --noconfirm /dist/berth-linux-amd64.pkg.tar.zst' \
  'pacman -Qo /usr/bin/berth && pacman -Q berth | grep -x "berth 0.0.0check.1-1"'

step "arm64 package architectures"
docker run --rm -v "$DIST:/dist:ro" debian:13-slim dpkg-deb --field /dist/berth-linux-arm64.deb Architecture | grep -x arm64
docker run --rm -v "$DIST:/dist:ro" fedora:latest rpm -qp --queryformat '%{ARCH}\n' /dist/berth-linux-arm64.rpm | grep -x aarch64
docker run --rm -v "$DIST:/dist:ro" archlinux:latest sh -c \
  'bsdtar -xOf /dist/berth-linux-arm64.pkg.tar.zst .PKGINFO' | grep -x 'arch = aarch64'

step "image"
for arch in amd64 arm64; do
  docker build --quiet --platform "linux/$arch" --build-context "dist=$DIST" \
    -f contrib/packaging/Dockerfile -t "$TAG-$arch" .
  docker image inspect --format '{{.Architecture}}' "$TAG-$arch" | grep -x "$arch"
done
docker run --rm "$TAG-amd64" version | grep -F "$VERSION"

step "daemon in the image without a GPU: it says so and exits 2"
code=0
docker run --rm "$TAG-amd64" > "$TMP/daemon.log" 2>&1 || code=$?
cat "$TMP/daemon.log"
test "$code" -eq 2
grep -q 'no supported GPU backend' "$TMP/daemon.log"

step "ok"
