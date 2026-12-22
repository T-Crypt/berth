#!/usr/bin/env bash
# Copyright 2026 Trevin Tindall (T-Crypt)
# SPDX-License-Identifier: Apache-2.0

# Build the deb, rpm and Arch packages for amd64 and arm64 around release
# binaries that already exist.
#
#   contrib/packaging/packages.sh VERSION DIST
#
# DIST holds berth-linux-amd64 and berth-linux-arm64; the packages land beside
# them as berth-linux-<arch>.deb, .rpm and .pkg.tar.zst. VERSION has no
# leading v.
set -euo pipefail

if [ $# -ne 2 ]; then
  echo "usage: $0 VERSION DIST" >&2
  exit 2
fi
VERSION=$1
DIST=$(cd "$2" && pwd)
cd "$(dirname "$0")/../.."

NFPM=github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.2

STAGE=$(mktemp -d)
trap 'rm -rf "$STAGE"' EXIT

# The units in contrib/ name a binary in the user's home. The packaged ones
# name /usr/bin/berth and govern every card, as `berth service install` does.
for unit in berthd berth-gateway berth-harbor berth-notify; do
  sed -e '/^# Install:/d' -e '/^# Undo:/d' \
    -e 's|berthd for GPU 0|berthd for every card|' \
    -e 's|%h/\.local/bin/berth|/usr/bin/berth|g' \
    -e 's|^\(ExecStart=.* daemon\) --gpu 0 |\1 --gpu all |' \
    "contrib/$unit.service" > "$STAGE/$unit.service"
  if grep -q '%h' "$STAGE/$unit.service" || ! grep -q '^ExecStart=/usr/bin/berth ' "$STAGE/$unit.service"; then
    echo "$unit.service: ExecStart does not name /usr/bin/berth" >&2
    exit 1
  fi
done

# nfpm drops a pre-release label from an Arch version, so rc.1 and the release
# would look the same to pacman. 0.8.0rc.1 sorts before 0.8.0.
arch_version=${VERSION/-/}

# File times inside the packages come from the commit, not the clock.
SOURCE_DATE_EPOCH=${SOURCE_DATE_EPOCH:-$(git log -1 --format=%ct)}
export VERSION DIST STAGE SOURCE_DATE_EPOCH

for ARCH in amd64 arm64; do
  export ARCH
  if [ ! -f "$DIST/berth-linux-$ARCH" ]; then
    echo "$DIST/berth-linux-$ARCH: not there, build it first" >&2
    exit 1
  fi
  for format in deb:deb rpm:rpm archlinux:pkg.tar.zst; do
    version=$VERSION
    if [ "$format" = archlinux:pkg.tar.zst ]; then version=$arch_version; fi
    # nfpm needs a newer Go than go.mod names, so the go command fetches one
    # for this tool alone.
    VERSION=$version GOTOOLCHAIN=auto go run "$NFPM" package --config contrib/packaging/nfpm.yaml \
      --packager "${format%%:*}" --target "$DIST/berth-linux-$ARCH.${format#*:}"
  done
done
