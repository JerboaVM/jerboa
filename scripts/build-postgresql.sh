#!/usr/bin/env bash
# Build the PostgreSQL package: the server compiled from the upstream source,
# its contrib extensions, and a data directory made by initdb at build time,
# because initdb cannot run in the guest (it runs postgres as a child
# program, and the kernel has no exec).
#
# The cluster has the defaults of the official Docker image: superuser
# "postgres" (password "postgres", to change at first use), database
# "postgres", UTF-8, listen_addresses = '*', and scram-sha-256 for every
# host. It is at /var/lib/postgresql/data/pgdata, so a volume mounted on
# /var/lib/postgresql/data and seeded from this package holds it.
#
# Two lines of the source are changed, both for a single-application VM
# where the server is the only program and its files are the image's:
# - postgres refuses to run as root; in the guest there is no other user
#   whose files it could reach, and Jerboa's images and volumes are owned
#   by root, so the check is skipped;
# - postgres refuses a data directory that others can read; package
#   archives and Burrow images keep directories at 0755, so that check is
#   skipped too.
# The server forks a process per connection: the image needs the kernel's
# fork capability ([program] fork in unikernel.toml).
#
# initdb picks the cluster's system identifier from the clock and its pid,
# and a random SCRAM salt: no two builds are the same, and every server
# seeded from one published build shares that identifier (only replication
# and WAL archives read it) and the default password's salt. The recipe is
# marked "reproducible": false, so a rebuild never replaces a published
# archive (scripts/package-index.py). pg_resetwal has no option to set the
# identifier and the guest cannot run initdb, so a volume keeps the package's.
set -euo pipefail

NAME="${PACKAGE_NAME:-postgresql}"
VERSION="${PACKAGE_VERSION:?}"
SOURCE_URL="${SOURCE_URL:-https://ftp.postgresql.org/pub/source/v${VERSION}/postgresql-${VERSION}.tar.bz2}"
# The superuser's password in the data directory the package ships.
PASSWORD="${POSTGRES_DEFAULT_PASSWORD:-postgres}"

PACKAGE_ROOT="$(pwd)"
# A fixed build directory: compilers embed it in their output.
TMPDIR="/tmp/jerboa-pkg-${NAME}-${VERSION}"
rm -rf "$TMPDIR" && mkdir -p "$TMPDIR"
trap 'rm -rf "$TMPDIR"' EXIT

echo "Building ${NAME}:${VERSION}..."
export DEBIAN_FRONTEND=noninteractive
apt-get install -y --no-install-recommends libicu-dev liblz4-dev libzstd-dev uuid-dev libxml2-dev libssl-dev bzip2 >/dev/null

curl -fSL -o "$TMPDIR/postgresql.tar.bz2" "$SOURCE_URL"
tar -xjf "$TMPDIR/postgresql.tar.bz2" -C "$TMPDIR"
cd "$TMPDIR/postgresql-${VERSION}"

# The two checks described above. Each edit must apply exactly once, or the
# build stops: a new release that moved them needs this script looked at.
patch_once() {
	python3 - "$@" <<'PY'
import sys
path, old, new = sys.argv[1:]
text = open(path).read()
if text.count(old) != 1:
    sys.exit(f"Error: expected one {old!r} in {path}, found {text.count(old)}")
open(path, "w").write(text.replace(old, new))
PY
}
patch_once src/backend/main/main.c 'if (geteuid() == 0)' 'if (0 && geteuid() == 0)'
patch_once src/backend/utils/init/miscinit.c 'if (stat_buf.st_mode & PG_MODE_MASK_GROUP)' 'if (0 && (stat_buf.st_mode & PG_MODE_MASK_GROUP))'

# Installed in the build container's /usr/local, where the package's guest
# paths are: the shared-library closure of the server and its extensions is
# then resolved where it will be (libpq for dblink and postgres_fdw).
./configure --prefix=/usr/local --with-openssl --with-icu --with-lz4 --with-zstd \
	--with-libxml --with-uuid=e2fs --without-readline 2>&1 | tail -n 20
make -j"$(nproc)" world-bin 2>&1 | tail -n 5
make install-world-bin 2>&1 | tail -n 3

OUTDIR="${PACKAGE_ROOT}/dist/pkg/${NAME}/${VERSION}"
ROOTFS="${OUTDIR}/rootfs"
mkdir -p "$ROOTFS/usr/local"
cp /usr/local/bin/postgres "$OUTDIR/postgres"
# What the server reads at run time: its extensions and libraries, and the
# share tree (time zones, extension scripts, the sample configuration).
mkdir -p "$ROOTFS/usr/local/lib"
cp -a /usr/local/lib/postgresql "$ROOTFS/usr/local/lib/"
cp -a /usr/local/lib/libpq.so* "$ROOTFS/usr/local/lib/"
mkdir -p "$ROOTFS/usr/local/share"
cp -a /usr/local/share/postgresql "$ROOTFS/usr/local/share/"
# The archive keeps files, not links: each link becomes a copy.
find "$ROOTFS" -type l | while read -r link; do
	target="$(readlink -f "$link")"
	rm "$link" && cp "$target" "$link"
done

# The data directory, made by a user that is not root (initdb refuses
# root), as the Docker image's entry point makes it.
id builder >/dev/null 2>&1 || useradd --system --no-create-home builder
PGDATA_HOST="$TMPDIR/data/pgdata"
mkdir -p "$TMPDIR/data"
chown builder "$TMPDIR/data"
printf '%s\n' "$PASSWORD" > "$TMPDIR/pwfile"
chown builder "$TMPDIR/pwfile"
runuser -u builder -- /usr/local/bin/initdb -D "$PGDATA_HOST" \
	--username=postgres --pwfile="$TMPDIR/pwfile" \
	--encoding=UTF8 --locale=C --locale-provider=builtin --builtin-locale=C.UTF-8 \
	--auth-local=trust --auth-host=scram-sha-256 --no-instructions
rm -f "$TMPDIR/pwfile"
cat >> "$PGDATA_HOST/postgresql.conf" <<'EOF'

# Jerboa: the defaults of the official Docker image, for a server in a VM.
listen_addresses = '*'
# Nothing else runs in the guest to connect through a Unix socket.
unix_socket_directories = ''
EOF
# As the Docker image does with POSTGRES_PASSWORD set: every host, with a
# password.
printf '\n# Jerboa: as the official Docker image, every host with a password.\nhost all all all scram-sha-256\n' >> "$PGDATA_HOST/pg_hba.conf"
mkdir -p "$ROOTFS/var/lib/postgresql/data"
cp -a "$PGDATA_HOST" "$ROOTFS/var/lib/postgresql/data/"
chown -R root:root "$ROOTFS"

echo "Built ${NAME}:${VERSION}"
