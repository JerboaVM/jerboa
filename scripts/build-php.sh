#!/usr/bin/env bash
# Build PHP runtime package for unikernel images.
# Compiles PHP CLI with standard web/data extensions (json, openssl, sockets,
# mbstring, pdo_sqlite, zlib, xml, dom, phar, posix).
set -euo pipefail

NAME="${PACKAGE_NAME:-php}"
VERSION="${PACKAGE_VERSION:-8.4.29}"
SOURCE_URL="${SOURCE_URL:-https://www.php.net/distributions/php-${VERSION}.tar.xz}"

PACKAGE_ROOT="$(pwd)"
# A fixed build directory: compilers and build systems embed it in their
# output, so a random one makes every build different.
TMPDIR="/tmp/jerboa-pkg-${NAME}-${VERSION}"
rm -rf "$TMPDIR" && mkdir -p "$TMPDIR"
trap 'rm -rf "$TMPDIR"' EXIT

echo "Building ${NAME}:${VERSION}..."

curl -fSL -o "$TMPDIR/php.tar.xz" "$SOURCE_URL"
tar -xf "$TMPDIR/php.tar.xz" -C "$TMPDIR"

cd "$TMPDIR/php-${VERSION}"
./configure \
  --prefix=/usr/local \
  --disable-all \
  --disable-cgi \
  --disable-phpdbg \
  --enable-cli \
  --enable-ctype \
  --enable-dom \
  --enable-fileinfo \
  --enable-filter \
  --enable-mbstring \
  --enable-pdo \
  --enable-phar \
  --enable-posix \
  --enable-session \
  --enable-sockets \
  --enable-tokenizer \
  --enable-xml \
  --with-libxml \
  --with-openssl \
  --with-pdo-sqlite \
  --with-zlib
make -j"$(nproc)" || make
make install DESTDIR="$TMPDIR/install"

BINARY="$TMPDIR/install/usr/local/bin/php"
if [ ! -f "$BINARY" ]; then
  echo "Error: php binary not found at $BINARY"
  exit 1
fi

"$BINARY" -r 'echo json_encode(["php" => PHP_VERSION]) . "\n";'

OUTDIR="${PACKAGE_ROOT}/dist/pkg/${NAME}/${VERSION}"
mkdir -p "$OUTDIR"
cp "$BINARY" "$OUTDIR/php"
chmod +x "$OUTDIR/php"

# Note: archive-package.py invokes `jerboa pkg create`, which resolves the full
# ELF shared-library closure via pkg.LocalFiles for the binary and mapped ELF files.
echo "Built ${NAME}:${VERSION}"
