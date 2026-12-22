#!/usr/bin/env bash
# Package official MongoDB Community Server (SSPL-1.0) binaries for Ubuntu 24.04
# (amd64 and arm64), including required SSPL license and third-party notices.
set -euo pipefail

NAME="${PACKAGE_NAME:-mongodb}"
VERSION="${PACKAGE_VERSION:?}"
SOURCE_URL="${SOURCE_URL:?}"

PACKAGE_ROOT="$(pwd)"
TMPDIR="/tmp/jerboa-pkg-${NAME}-${VERSION}"
rm -rf "$TMPDIR" && mkdir -p "$TMPDIR"
trap 'rm -rf "$TMPDIR"' EXIT

echo "Packaging ${NAME}:${VERSION}..."
export DEBIAN_FRONTEND=noninteractive
apt-get install -y --no-install-recommends libcurl4 liblzma5 libssl3t64 >/dev/null 2>&1 || true

curl -fSL -o "$TMPDIR/mongodb.tgz" "$SOURCE_URL"
tar -xzf "$TMPDIR/mongodb.tgz" -C "$TMPDIR"

TOP="$(find "$TMPDIR" -mindepth 1 -maxdepth 1 -type d -name 'mongodb-*' | head -n1)"
BINARY="${TOP}/bin/mongod"
if [ ! -f "$BINARY" ]; then
  echo "Error: mongod binary not found under $TMPDIR"
  exit 1
fi

OUTDIR="${PACKAGE_ROOT}/dist/pkg/${NAME}/${VERSION}"
ROOTFS="${OUTDIR}/rootfs"
mkdir -p "$OUTDIR" "$ROOTFS/data/db" "$ROOTFS/usr/share/doc/mongodb"
cp "$BINARY" "$OUTDIR/mongod"
chmod +x "$OUTDIR/mongod"

# Preserve SSPL-1.0 license and third-party notices inside the image.
for doc in LICENSE-Community.txt THIRD-PARTY-NOTICES MPL-2 README; do
  [ -f "${TOP}/${doc}" ] && cp "${TOP}/${doc}" "$ROOTFS/usr/share/doc/mongodb/"
done

ldd "$OUTDIR/mongod" 2>/dev/null | grep "=>" | awk '{print $3}' | while read -r lib; do
  if [ -f "$lib" ]; then
    cp "$lib" "$OUTDIR/"
  fi
done || true

echo "Built ${NAME}:${VERSION}"
