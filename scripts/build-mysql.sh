#!/usr/bin/env bash
# Build the MySQL package from Oracle's own generic Linux build (the
# "minimal" tarball on amd64, the full one on arm64, where there is no
# minimal), with a data directory initialized at build time: initializing
# needs a server run of its own, separate from the one that serves, and the
# guest runs one.
#
# The defaults are the official Docker image's: datadir /var/lib/mysql,
# port 3306 (and 33060 for the X protocol), configuration /etc/my.cnf with
# /etc/mysql/conf.d/ included, and the root account for every host,
# root@'%', with the password "root" (to change at first use). The server's
# UUID and its TLS certificates are not shipped: the server makes its own at
# first start, as each Docker container does.
#
# --initialize writes timestamps and random salts: no two builds are the
# same, so the recipe is marked "reproducible": false and a rebuild never
# replaces a published archive (scripts/package-index.py).
set -euo pipefail

NAME="${PACKAGE_NAME:-mysql}"
VERSION="${PACKAGE_VERSION:?}"
SOURCE_URL="${SOURCE_URL:?}"
PASSWORD="${MYSQL_DEFAULT_ROOT_PASSWORD:-root}"

PACKAGE_ROOT="$(pwd)"
TMPDIR="/tmp/jerboa-pkg-${NAME}-${VERSION}"
rm -rf "$TMPDIR" && mkdir -p "$TMPDIR/src"
trap 'rm -rf "$TMPDIR"' EXIT

echo "Building ${NAME}:${VERSION}..."
export DEBIAN_FRONTEND=noninteractive
apt-get install -y --no-install-recommends libaio1t64 libnuma1 >/dev/null
# Oracle links libaio.so.1; Ubuntu 24.04 names it libaio.so.1t64 (the same
# library, rebuilt for 64-bit time). The package then holds it as libaio.so.1.
libdir="/usr/lib/$(uname -m)-linux-gnu"
[ -e "$libdir/libaio.so.1" ] || ln -s libaio.so.1t64 "$libdir/libaio.so.1"

curl -fSL -o "$TMPDIR/mysql.tar.xz" "$SOURCE_URL"
tar -xJf "$TMPDIR/mysql.tar.xz" -C "$TMPDIR/src" --strip-components=1

# In the build container's /usr/local, where the package's guest paths are:
# mysqld finds its base directory from its own path (../), and its private
# libraries through $ORIGIN/../lib/private.
rm -rf /usr/local/lib/private /usr/local/lib/plugin /usr/local/share/mysql-files
install -m 0755 "$TMPDIR/src/bin/mysqld" /usr/local/bin/mysqld
mkdir -p /usr/local/lib /usr/local/share
cp -a "$TMPDIR/src/lib/private" /usr/local/lib/private
mkdir -p /usr/local/lib/plugin
# The plugins without their debug builds (the full tarball has both).
find "$TMPDIR/src/lib/plugin" -maxdepth 1 -type f -name '*.so' -exec cp {} /usr/local/lib/plugin/ \;
cp -a "$TMPDIR/src/share/." /usr/local/share/

OUTDIR="${PACKAGE_ROOT}/dist/pkg/${NAME}/${VERSION}"
ROOTFS="${OUTDIR}/rootfs"
mkdir -p "$ROOTFS/usr/local/lib" "$ROOTFS/usr/local/share" "$ROOTFS/etc/mysql/conf.d" \
	"$ROOTFS/var/run/mysqld" "$ROOTFS/var/lib/mysql-files" "$ROOTFS/tmp"
cp /usr/local/bin/mysqld "$OUTDIR/mysqld"
# The plugins only: the private libraries they and mysqld link come with
# the shared-library closure, from /usr/local/lib/private (a copy here too
# would be listed twice).
cp -a /usr/local/lib/plugin "$ROOTFS/usr/local/lib/"
cp -a "$TMPDIR/src/share/." "$ROOTFS/usr/local/share/"

cat > "$ROOTFS/etc/my.cnf" <<'EOF'
# The configuration of the official Docker image, for a server in a VM.
# Files in /etc/mysql/conf.d/ are read after this one: add yours there.
[mysqld]
host-cache-size=0
skip-name-resolve
datadir=/var/lib/mysql
socket=/var/run/mysqld/mysqld.sock
mysqlx-socket=/var/run/mysqld/mysqlx.sock
pid-file=/var/run/mysqld/mysqld.pid
secure-file-priv=/var/lib/mysql-files
# The guest's only user: mysqld otherwise refuses to start as root.
user=root
basedir=/usr/local
plugin-dir=/usr/local/lib/plugin
# InnoDB's Linux native AIO (io_setup and io_submit) is not in the kernel;
# its own I/O threads do the same work.
innodb-use-native-aio=OFF
# One NUMA node in a VM: no memory policy to set.
innodb-numa-interleave=OFF

[client]
socket=/var/run/mysqld/mysqld.sock

!includedir /etc/mysql/conf.d/
EOF
cp "$ROOTFS/etc/my.cnf" /etc/my.cnf

# Initialize, as the Docker entry point does with MYSQL_ROOT_PASSWORD set.
cat > "$TMPDIR/init.sql" <<EOF
ALTER USER 'root'@'localhost' IDENTIFIED BY '${PASSWORD}';
CREATE USER 'root'@'%' IDENTIFIED BY '${PASSWORD}';
GRANT ALL ON *.* TO 'root'@'%' WITH GRANT OPTION;
EOF
mkdir -p /var/run/mysqld /var/lib/mysql-files /etc/mysql/conf.d
rm -rf "$TMPDIR/data"
/usr/local/bin/mysqld --defaults-file=/etc/my.cnf --initialize-insecure \
	--datadir="$TMPDIR/data" --init-file="$TMPDIR/init.sql"
rm -f "$TMPDIR/init.sql"
# Made per server at first start: shipping them would give every server
# the same UUID and the same TLS private key.
rm -f "$TMPDIR/data/auto.cnf" "$TMPDIR"/data/*.pem
mkdir -p "$ROOTFS/var/lib"
cp -a "$TMPDIR/data" "$ROOTFS/var/lib/mysql"

find "$ROOTFS" -type l | while read -r link; do
	target="$(readlink -f "$link")"
	rm "$link" && cp "$target" "$link"
done
chown -R root:root "$ROOTFS"
echo "Built ${NAME}:${VERSION}"
