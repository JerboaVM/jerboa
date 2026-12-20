# Jerboa v0.1.4

Validation evidence. The [changelog entry](../../../CHANGELOG.md#014---2026-12-20) says what changes.

Candidate: [50555667602](https://github.com/JerboaVM/jerboa/actions/runs/50555667602).

- Engine: `fbcaef587c8fc32013fabb01e05db9300b9fec61`
- Desktop: `b6e772983d1b1f029da68ed743cc2199aa2b01ae`
- Spark: 0.3.1, `e2912f6b99ec9c7982744b62a38bca7a360bb7eb` (`spark.lock`)
- Rust kernel and burrow: 0.2.0 (`rust-kernel.lock`)
- Product: `v0.1.4`

## Native Mac

The candidate's actual app ZIP passed `scripts/release/native-macos.sh` on a physical Apple Silicon Mac (M5) running macOS 27.2.1. The run used an isolated daemon and temporary VM state.

App: `jerboa-desktop-0.1.4-macos-arm64.zip`.

SHA-256: `35a7b76c7dad62454c5e3359115a5e6c760c6bb6932dad9c822d27f62c047d98`. It matches `native_macos_app.sha256` in the candidate's signed inventory.

- [Machine-readable result](native-macos.json)
- [Test output](native-macos.log)

The script runs the suites listed in the result:
- start and stop;
- networks and Compose;
- statistics;
- snapshots, including a VM with volumes;
- image configuration and host folders.

These are functional checks, not throughput benchmarks.

**Not exercised:**
- Jerboa Desktop itself was not opened; only the binaries inside the packaged app ran. This includes quitting the app and its "Restart engine", which stop the VMs.
- Two opt-in database initialization tests were skipped:
  - against real PostgreSQL and MySQL servers (`TestDBInitPostgres`, `TestDBInitMySQL`, `JERBOA_E2E_DB=1`);
  - the slow scenario that bounds an initialization (`JERBOA_E2E_SLOW=1`).

  The failure scenarios of database initialization ran. The hand tests ran the `jerboa/postgres` image with its real client.
- `TestSharedFoldersRefused` is for a Spark that cannot share folders. The candidate's Spark can, so `TestSharedFolders` ran instead.

## Daemon restart, crash and stop with running VMs

This version is about what happens to running VMs when the daemon goes away. Both candidates were tested by hand on this Mac (arm64, Hypervisor.framework) and on an Ubuntu 26.04 x86_64 host with KVM and systemd 259. On Linux the test used a service unit that reproduces the one `install.sh` writes.

Each test had two VMs running: one with a published port, and one with `--rm` whose guest writes to its console without pause.
- `jerboa daemon restart`, `systemctl restart`, a `kill -9` of the daemon, and reinstalling over this version:
  - the VMs went on with the same Spark process;
  - the next daemon took them over: logs, `logs -f`, `exec`, stats, health, the published port with a real request, the network between VMs, snapshots, `stop`, `rm` and `--rm`;
  - while no daemon ran, the VMs' network was down, and it came back on its own.
- 20 consecutive `daemon restart` on the Mac all exited 0.
- `jerboa daemon stop`, `systemctl stop`, `systemctl disable --now` and the uninstall steps stopped the VMs in order:
  - the `--rm` VM was removed;
  - no Spark process or workspace was left;
  - a program that ignores SIGTERM ended after about 10 seconds.
- Upgrading from v0.1.3 behaved as documented. On Linux the installer stops the VMs one last time. On the Mac the new CLI warns that the VMs end with the old daemon.
- On Linux, a VM with `--memory-max` was stopped in order on a restart, and a VM without limits survived it.

A general regression pass also ran on both machines:
- the lifecycle with JSON output;
- the official `jerboa/postgres`, `jerboa/redis`, `jerboa/nginx` and `jerboa/memcached` images with their real clients;
- Compose, build, snapshots, `system df` and `doctor`.

The previous candidate of this version ([50537732706](https://github.com/JerboaVM/jerboa/actions/runs/50537732706)) had two Linux faults:
- Under the systemd service, a snapshot of a VM taken over after a restart failed: Spark's workspace was in the service's private `/tmp`, which systemd removes.
- A `stop` of a `--rm` VM could return before the VM was removed.

[#507](https://github.com/JerboaVM/jerboa/pull/507) fixes both, with unit tests and an extended end-to-end test. This candidate is that fix on top of the previous one. A short round on this candidate checked it on both machines:
- snapshot create and restore after `systemctl restart` and after `kill -9`;
- 25 runs of `stop` then an immediate `run` with the same name, each with `stop` and with `stop --force`, on each machine, with no failure;
- the restart, crash and stop behaviour again.

**Not exercised:** downgrading to v0.1.3, and systemd older than 254.

## Linux

The candidate ran the validation suites on the KVM runner: unit, integration and end-to-end, with the Spark and Rust kernel versions that the lock files pin.

## Windows

The candidate packaged the Desktop installer with the native engine: `jerboad.exe`, Spark, `burrow.exe` and the x86_64 Rust kernel. It checked every piece the installer carries. The Windows Hypervisor Platform end-to-end suite passed on the candidate engine commit on main. Windows keeps its previous behaviour for running VMs when the daemon stops.
