#!/usr/bin/env bash
# Build Ruby runtime package for unikernel images.
# Compiles Ruby from source with /usr/local prefix and stages its standard library.
set -euo pipefail

NAME="${PACKAGE_NAME:-ruby}"
VERSION="${PACKAGE_VERSION:-3.4.13}"
MINOR="${VERSION%.*}"
SOURCE_URL="${SOURCE_URL:-https://cache.ruby-lang.org/pub/ruby/${MINOR}/ruby-${VERSION}.tar.gz}"

PACKAGE_ROOT="$(pwd)"
# A fixed build directory: compilers and build systems embed it in their
# output, so a random one makes every build different.
TMPDIR="/tmp/jerboa-pkg-${NAME}-${VERSION}"
rm -rf "$TMPDIR" && mkdir -p "$TMPDIR"
trap 'rm -rf "$TMPDIR"' EXIT

echo "Building ${NAME}:${VERSION}..."

curl -fSL -o "$TMPDIR/ruby.tar.gz" "$SOURCE_URL"
tar -xf "$TMPDIR/ruby.tar.gz" -C "$TMPDIR"

cd "$TMPDIR/ruby-${VERSION}"
./configure \
  --prefix=/usr/local \
  --disable-shared \
  --disable-install-doc \
  --disable-install-rdoc \
  --disable-install-capi \
  --without-gmp \
  --without-jemalloc \
  --with-out-ext=tk,tkutil,cgi
make -j"$(nproc)" || make
make install DESTDIR="$TMPDIR/install"

BINARY="$TMPDIR/install/usr/local/bin/ruby"
if [ ! -f "$BINARY" ]; then
  echo "Error: ruby binary not found at $BINARY"
  exit 1
fi

OUTDIR="${PACKAGE_ROOT}/dist/pkg/${NAME}/${VERSION}"
mkdir -p "$OUTDIR/rootfs/usr/local/lib"
cp "$BINARY" "$OUTDIR/ruby"
chmod +x "$OUTDIR/ruby"
cp -a "$TMPDIR/install/usr/local/lib/ruby" "$OUTDIR/rootfs/usr/local/lib/"
# Drop static archives, object files and docs that a unikernel never loads.
find "$OUTDIR/rootfs" -type f \( -name '*.a' -o -name '*.o' -o -name '*.ri' \) -delete
# Package archives keep files, not symlinks: turn links into copies.
find "$OUTDIR/rootfs" -type l | while read -r link; do
  if ! target="$(readlink -f "$link")" || [ ! -f "$target" ]; then
    echo "Error: cannot resolve symlink $link -> ${target:-<missing>}"
    exit 1
  fi
  rm "$link"
  cp "$target" "$link"
done

# Verify Ruby runs with the staged standard library (json + socket).
RUBYLIB="$(find "$OUTDIR/rootfs/usr/local/lib/ruby" -maxdepth 2 -type d | paste -sd: -)" \
  "$OUTDIR/ruby" -r json -r socket -e 'puts JSON.generate(ruby: RUBY_VERSION)'

# Note: archive-package.py invokes `jerboa pkg create`, which resolves the full
# ELF shared-library closure via pkg.LocalFiles for the binary and mapped ELF files.
echo "Built ${NAME}:${VERSION}"
