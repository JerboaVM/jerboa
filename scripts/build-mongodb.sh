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
# packages.yml verifies the archive SHA-256 against scripts/release/packages.json
# before passing file://... as SOURCE_URL, and already installs curl/libssl/liblzma.
curl -fSL -o "$TMPDIR/mongodb.tgz" "$SOURCE_URL"
tar -xzf "$TMPDIR/mongodb.tgz" -C "$TMPDIR"

shopt -s nullglob
tops=("$TMPDIR"/mongodb-*)
shopt -u nullglob
if [ "${#tops[@]}" -ne 1 ] || [ ! -d "${tops[0]}" ]; then
  echo "Error: expected exactly one mongodb-* directory under $TMPDIR, found ${#tops[@]}"
  exit 1
fi
TOP="${tops[0]}"
BINARY="${TOP}/bin/mongod"
if [ ! -f "$BINARY" ]; then
  echo "Error: mongod binary not found at $BINARY"
  exit 1
fi

OUTDIR="${PACKAGE_ROOT}/dist/pkg/${NAME}/${VERSION}"
ROOTFS="${OUTDIR}/rootfs"
mkdir -p "$OUTDIR" "$ROOTFS/data/db" "$ROOTFS/usr/share/doc/mongodb"
cp "$BINARY" "$OUTDIR/mongod"
chmod +x "$OUTDIR/mongod"

# Preserve mandatory SSPL-1.0 license and third-party notices inside the image.
for required in LICENSE-Community.txt THIRD-PARTY-NOTICES; do
  if [ ! -f "${TOP}/${required}" ]; then
    echo "Error: required MongoDB license file missing: ${TOP}/${required}"
    exit 1
  fi
  cp "${TOP}/${required}" "$ROOTFS/usr/share/doc/mongodb/"
done
for optional in MPL-2 README; do
  [ -f "${TOP}/${optional}" ] && cp "${TOP}/${optional}" "$ROOTFS/usr/share/doc/mongodb/"
done

"$OUTDIR/mongod" --version | head -n 5

# Note: archive-package.py invokes `jerboa pkg create`, which resolves the full
# ELF shared-library closure via pkg.LocalFiles for the binary and mapped ELF files.
echo "Built ${NAME}:${VERSION}"
