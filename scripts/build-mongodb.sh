#!/usr/bin/env bash
# MongoDB's own build of mongod (see build-prebuilt.sh), installed as
# /usr/local/bin/mongod, with the one file it cannot start without.
#
# mongod's allocator (tcmalloc) aborts when it cannot read the list of
# possible CPUs from /sys/devices/system/cpu/possible, and the Jerboa kernel
# has no sysfs. The package carries that file as a regular file: "0-63" is an
# upper bound, as on Linux, where it lists more CPUs than are online; the CPUs
# mongod runs on are read from sched_getaffinity. It holds for VMs of up to
# 64 vCPUs.
set -euo pipefail

NAME="${PACKAGE_NAME:?}"
VERSION="${PACKAGE_VERSION:?}"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
"$here/build-prebuilt.sh"

OUTDIR="dist/pkg/${NAME}/${VERSION}"
mv "$OUTDIR/${NAME}" "$OUTDIR/mongod"
mkdir -p "$OUTDIR/rootfs/sys/devices/system/cpu" "$OUTDIR/rootfs/data/db" "$OUTDIR/rootfs/data/configdb" "$OUTDIR/rootfs/tmp"
printf '0-63\n' > "$OUTDIR/rootfs/sys/devices/system/cpu/possible"
echo "Packaged ${NAME}:${VERSION} as /usr/local/bin/mongod"
