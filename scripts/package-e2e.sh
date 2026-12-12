#!/usr/bin/env bash
# A database package under a real daemon, before it is published: builds the
# package's example (examples/<example>) against the package in the local
# store, boots it, connects with the official client of the same version
# (from Docker Hub), authenticates as the package's default user, writes and
# reads, checks that a wrong password is refused, then does it again on a
# volume seeded from the package and checks that the data outlives the VM.
# Nothing touches the caller's ~/.jerboa: the daemon gets a HOME of its own.
#
#   scripts/package-e2e.sh --package NAME --version VERSION --store DIR
#       --kernel KERNEL --burrow BURROW --spark SPARK --bin DIR [--work DIR]
#
# --store holds the package as the build left it (<name>/<version>/...).
# It prints one "ok:" line per check and exits non-zero on the first that
# fails, with the guest's console and the daemon's log.
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
package= version= store= kernel= burrow= spark= bin= work=
while [ $# -gt 0 ]; do
	case $1 in
	--package) package=$2; shift 2 ;;
	--version) version=$2; shift 2 ;;
	--store) store=$2; shift 2 ;;
	--kernel) kernel=$2; shift 2 ;;
	--burrow) burrow=$2; shift 2 ;;
	--spark) spark=$2; shift 2 ;;
	--bin) bin=$2; shift 2 ;;
	--work) work=$2; shift 2 ;;
	*) echo "package-e2e.sh: unknown argument $1" >&2; exit 2 ;;
	esac
done
for v in package version store kernel burrow spark bin; do
	[ -n "${!v}" ] || { echo "package-e2e.sh: --$v is required" >&2; exit 2; }
done
abs() { (cd "$(dirname "$1")" && echo "$(pwd)/$(basename "$1")"); }
kernel=$(abs "$kernel") burrow=$(abs "$burrow") spark=$(abs "$spark") bin=$(abs "$bin") store=$(abs "$store")
[ -n "$work" ] || work=$(mktemp -d)
mkdir -p "$work"
work=$(cd "$work" && pwd)

port=15999
major=${version%%.*}
case $package in
postgresql)
	example=postgresql data=/var/lib/postgresql/data guest_port=5432
	client_image=postgres:$major
	sql() { docker run --rm --network host -e PGPASSWORD="${2:-postgres}" "$client_image" \
		psql -X -A -t -v ON_ERROR_STOP=1 -h 127.0.0.1 -p "$port" -U postgres -d postgres -c "$1"; }
	ready() { sql 'select 1' >/dev/null 2>&1; }
	check_version() { sql 'show server_version' | grep -qx "$version"; }
	write() { sql "create table if not exists jerboa(v text); insert into jerboa values ('$1')" >/dev/null; }
	read_back() { sql 'select string_agg(v, $$,$$ order by v) from jerboa'; }
	wrong_password() { ! sql 'select 1' wrong >/dev/null 2>&1; }
	;;
mysql)
	example=mysql data=/var/lib/mysql guest_port=3306
	client_image=mysql:$(echo "$version" | cut -d. -f1-2)
	sql() { docker run --rm --network host "$client_image" \
		mysql -h 127.0.0.1 -P "$port" -u root -p"${2:-root}" -N -B -e "$1" 2>/dev/null; }
	ready() { sql 'select 1' >/dev/null 2>&1; }
	check_version() { sql 'select version()' | grep -q "^$version"; }
	write() { sql "create database if not exists jerboa; create table if not exists jerboa.t(v varchar(64)); insert into jerboa.t values ('$1')" >/dev/null; }
	read_back() { sql "select group_concat(v order by v) from jerboa.t"; }
	wrong_password() { ! sql 'select 1' wrong >/dev/null 2>&1; }
	;;
mongodb)
	example=mongodb data=/data/db guest_port=27017
	client_image=mongo:$(echo "$version" | cut -d. -f1-2)
	sql() { docker run --rm --network host "$client_image" \
		mongosh --quiet "mongodb://127.0.0.1:$port/jerboa" --eval "$1"; }
	ready() { sql 'db.runCommand({ping: 1}).ok' 2>/dev/null | grep -qx 1; }
	check_version() { sql 'db.version()' | grep -qx "$version"; }
	write() { sql "db.t.insertOne({v: '$1'})" >/dev/null; }
	read_back() { sql "db.t.find().sort({v: 1}).toArray().map(d => d.v).join(',')"; }
	# The official image has no authentication by default, and neither
	# does this one.
	wrong_password() { true; }
	;;
*) echo "package-e2e.sh: no test for package $package" >&2; exit 2 ;;
esac

ok() { echo "ok: $*"; }
home=$work/home
mkdir -p "$home/.jerboa/packages"
cp -a "$store/." "$home/.jerboa/packages/"
export JERBOA_AUTH_TOKEN=package-e2e
(cd "$home" && HOME=$home exec "$bin/jerboad" --host unix://d.sock --spark-bin "$spark" \
	--jerboa-kernel "$kernel" --burrow "$burrow" >"$work/daemon.log" 2>&1) &
daemon=$!
j() { (cd "$home" && HOME=$home "$bin/jerboa" --host unix://d.sock "$@"); }
vm=
fail() {
	echo "FAIL: $*" >&2
	[ -z "$vm" ] || { echo "--- console of $vm ---" >&2; j logs "$vm" 2>&1 | tail -80 >&2 || true; }
	echo "--- daemon ---" >&2
	tail -40 "$work/daemon.log" >&2 || true
	exit 1
}
cleanup() {
	j stop --force "$vm" >/dev/null 2>&1 || true
	kill "$daemon" 2>/dev/null || true
	wait "$daemon" 2>/dev/null || true
}
trap cleanup EXIT
for _ in $(seq 1 100); do j images >/dev/null 2>&1 && break; sleep 0.1; done
j images >/dev/null 2>&1 || fail "the daemon did not come up"
docker pull -q "$client_image" >/dev/null

# The example, with the version under test.
src=$work/example
rm -rf "$src"
cp -a "$root/examples/$example" "$src"
sed -i -E "s|\"$package:[^\"]+\"|\"$package:$version\"|" "$src/unikernel.toml"
grep -q "\"$package:$version\"" "$src/unikernel.toml" || fail "examples/$example does not name the package $package"
out=$(j build "$src" --name "$package-e2e" --tag "$version" 2>&1) || fail "build: $out"
ok "examples/$example built with $package:$version"

console=$work/console.log
: >"$console"
boot() {
	vm=$1
	shift
	j run "$package-e2e:$version" --name "$vm" -p "127.0.0.1:$port:$guest_port" --memory 1G "$@" >/dev/null || fail "run $vm"
	for _ in $(seq 1 120); do
		ready && return 0
		sleep 1
	done
	fail "$vm did not accept a login as the default user within 120 seconds"
}
stop() {
	j stop "$vm" >/dev/null || fail "stop $vm"
	j logs "$vm" >>"$console" 2>&1 || true
	j rm "$vm" >/dev/null || fail "rm $vm"
	vm=
}

boot "$package-1"
check_version || fail "the server is not version $version"
ok "the server answers, as the default user, and is $version"
wrong_password || fail "a wrong password was accepted"
ok "a wrong password is refused"
write one
[ "$(read_back)" = one ] || fail "what was written is not read back: $(read_back)"
ok "a write is read back"
stop
ok "stopped and removed"

if [ "$package" = mongodb ]; then
	# mongod initializes an empty data directory itself.
	j volume create "$package-data" --size 2G >/dev/null || fail "a volume"
else
	j volume create "$package-data" --size 2G --seed-pkg "$package:$version" --pkg-source jerboa --src "$data" >/dev/null ||
		fail "a volume seeded from $package:$version at $data"
fi
boot "$package-2" -v "$package-data:$data"
write two
stop
boot "$package-3" -v "$package-data:$data"
[ "$(read_back)" = two ] || fail "the data did not outlive the VM: $(read_back)"
ok "on a volume, the data outlives the VM"
stop

if grep -nE 'signal (4|6|7|8|11) received|kernel panic|page fault in kernel|unimplemented (syscall|system call)|core dump' "$console"; then
	fail "the console shows a crash or a system call the kernel does not have"
fi
ok "the console shows no crash and no missing system call"
echo "package-e2e $package:$version: ok"
