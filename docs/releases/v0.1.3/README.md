# Jerboa v0.1.3

Validation evidence. The [changelog entry](../../../CHANGELOG.md#013---2026-12-19) says what changes.

Candidate: [50476012432](https://github.com/JerboaVM/jerboa/actions/runs/50476012432).

- Engine: `8e131151547f0b801eb7eab04f55407fd386db93`
- Desktop: `b6e772983d1b1f029da68ed743cc2199aa2b01ae`
- Spark: 0.3.1, `e2912f6b99ec9c7982744b62a38bca7a360bb7eb` (`spark.lock`)
- Rust kernel and burrow: 0.2.0 (`rust-kernel.lock`)
- Product: `v0.1.3`

## Native Mac

The actual candidate app ZIP passed `scripts/release/native-macos.sh` on a physical Apple Silicon Mac (M5) running macOS 27.2.1, with an isolated daemon and temporary VM state.

App: `jerboa-desktop-0.1.3-macos-arm64.zip`.

SHA-256: `c06424c9a763e6331e61bc1861b1d75d79c203402cde141ad66de8a0a0eec8e8`. It matches `native_macos_app.sha256` in the candidate's signed inventory.

- [Machine-readable result](native-macos.json)
- [Test output](native-macos.log)

The script runs the suites listed in the result: start and stop, networks and Compose, statistics, snapshots (including a VM with volumes), and image configuration and host folders. These are functional checks, not throughput benchmarks.

The previous candidate of this version ([50430187884](https://github.com/JerboaVM/jerboa/actions/runs/50430187884)) failed the snapshot suite: after a daemon killed during a snapshot restore, the restarted daemon rolled the restore back but left the VM's console file, new in this version, in its runtime directory. [#498](https://github.com/JerboaVM/jerboa/pull/498) removes it, with a unit test, and this candidate is that fix on top of the previous one.

**Not exercised:**
- Jerboa Desktop itself was not opened; only the binaries inside the packaged app were run.
- Database initialization against real PostgreSQL and MySQL servers (`TestDBInitPostgres`, `TestDBInitMySQL`) and the slow scenario that bounds an initialization are opt-in (`JERBOA_E2E_DB=1`, `JERBOA_E2E_SLOW=1`) and were skipped; the failure scenarios of database initialization ran. The hand test of the previous candidate ran the `jerboa/postgres` and `jerboa/mysql` images with their real clients.
- `TestSharedFoldersRefused` is for a Spark that cannot share folders; the candidate's Spark can, so `TestSharedFolders` ran instead.

## Linux

The candidate ran the validation suites on the KVM runner: unit, integration and end-to-end, with Spark and the Rust kernel the locks pin.

Beyond the release suites, the previous candidate was tested by hand on this Mac (arm64, Hypervisor.framework) and on an Ubuntu 26.04 x86_64 host with KVM: a targeted check of every fix in this release, including the console bound of Spark 0.3.1 with no daemon reading (16 MiB cut to its last 4 MiB), and a general regression pass with every official `jerboa/*` image and its real client. This candidate differs from it only by #498.

## Windows

The candidate packaged the Desktop installer with the native engine (`jerboad.exe`, Spark, `burrow.exe` and the x86_64 Rust kernel) and checked every piece it carries. The Windows Hypervisor Platform end-to-end suite passed on the candidate engine commit on main.
