# Jerboa v0.1.5

Validation evidence. The [changelog entry](../../../CHANGELOG.md#015---2026-12-20) says what changes.

Candidate: [50740162262](https://github.com/JerboaVM/jerboa/actions/runs/50740162262).

- Engine: `7be8dfbcdf174daf4ddb37425695e7a70195de49`
- Desktop: `b6e772983d1b1f029da68ed743cc2199aa2b01ae`
- Spark: 0.3.2, `3f56b618ebf3d049a330103b0e9566196a9e06f1` (`spark.lock`)
- Rust kernel and burrow: 0.2.0 (`rust-kernel.lock`)
- Product: `v0.1.5`

## Native Mac

The candidate's actual app ZIP passed `scripts/release/native-macos.sh` on a physical Apple Silicon Mac (M5) running macOS 27.2.1. The run used an isolated daemon and temporary VM state.

App: `jerboa-desktop-0.1.5-macos-arm64.zip`.

SHA-256: `518e8f7b30f4d0a4bf1eab3360d089a844b84c7cde49b3a207fbeaeaaabeec5c`. It matches `native_macos_app.sha256` in the candidate's signed inventory.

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
- Jerboa Desktop itself was not opened; only the binaries inside the packaged app ran.
- Two opt-in database initialization tests were skipped:
  - against real PostgreSQL and MySQL servers (`TestDBInitPostgres`, `TestDBInitMySQL`, `JERBOA_E2E_DB=1`);
  - the slow scenario that bounds an initialization (`JERBOA_E2E_SLOW=1`).

  The failure scenarios of database initialization ran. The hand tests ran the `jerboa/postgres` image with its real client.
- `TestSharedFoldersRefused` is for a Spark that cannot share folders. The candidate's Spark can, so `TestSharedFolders` ran instead.

## Hand tests

Both candidates of this version were tested by hand on this Mac (arm64, Hypervisor.framework) and on an Ubuntu 26.04 x86_64 host with KVM, with the systemd service that `install.sh` writes.

The previous candidate ([50644859495](https://github.com/JerboaVM/jerboa/actions/runs/50644859495)) had two faults:
- On Linux, once an update replaced Spark's file, a VM still running could not be snapshotted, have its VMM restarted, or use user networking: Spark re-ran its own path, which named the deleted file (`…/spark (deleted): No such file or directory`). This was already the case in v0.1.4.
- `jerboa logs -f` ended when the daemon restarted.

Spark 0.3.2 ([JerboaVM/spark#77](https://github.com/JerboaVM/spark/pull/77)) runs the build it started from, and [#518](https://github.com/JerboaVM/jerboa/pull/518) ships it. [#519](https://github.com/JerboaVM/jerboa/pull/519) keeps `logs -f` following across a restart. This candidate is those fixes on top of the previous one. A short round on it checked, on both machines:
- reinstalling over running VMs: snapshot create and restore, `stop` then `run`, and a VM with user networking and a published port;
- updating from the previous candidate with VMs running: VMs started by the earlier Spark need a restart before a snapshot, as the changelog says;
- `logs -f` across `jerboa daemon restart`, `systemctl restart` and a `kill -9` of the daemon, compared line by line with the console file: no gap and no repeated line;
- `logs -f` errors: a removed VM, and a daemon that does not come back within a minute;
- 13 stops on the Mac and 14 on Linux, none left recorded as `stopping`, and 10 consecutive `daemon restart` that all exited 0;
- the official `jerboa/postgres` and `jerboa/redis` images with their real clients, Compose and `doctor`;
- integrity: every file of the candidate against its signed inventory, and the signatures of the manifest and the inventory.

Snapshots record the Spark build that took them, so snapshots taken with Spark 0.3.1 are not restored after this update. This is by design ([Snapshots](../../snapshots.md)); the changelog and the docs now say so.

**Not exercised:** downgrading to v0.1.4.

## Upgrade fixtures

The `v0.1.5` upgrade fixtures for darwin-arm64 and linux-amd64 were recorded from this candidate with `scripts/upgrade/make-fixture.py --candidate` and `make-fixture-docker.sh` before it was promoted, and the upgrade tests passed on both. They are committed after the promote.

## Linux

The candidate ran the validation suites on the KVM runner: unit, integration and end-to-end, with the Spark and Rust kernel versions that the lock files pin.

## Windows

The candidate packaged the Desktop installer with the native engine: `jerboad.exe`, Spark, `burrow.exe` and the x86_64 Rust kernel. It checked every piece the installer carries. The Windows Hypervisor Platform end-to-end suite passed on the candidate engine commit on main.
