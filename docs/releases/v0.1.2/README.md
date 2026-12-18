# Jerboa v0.1.2

Validation evidence. The [changelog entry](../../../CHANGELOG.md#012---2026-12-16) says what changes.

Candidate: [50188524268](https://github.com/JerboaVM/jerboa/actions/runs/50188524268).

- Engine: `9cd3a76c0e7e7ff572b5e7ca1329b918386993ee`
- Desktop: `b6e772983d1b1f029da68ed743cc2199aa2b01ae`
- Spark: 0.3.0, `6eea8e98f22d0ba79441d93b9b81cddabb2ca18f` (`spark.lock`)
- Rust kernel and burrow: 0.2.0 (`rust-kernel.lock`)
- Product: `v0.1.2`

## Native Mac

The actual candidate app ZIP passed `scripts/release/native-macos.sh` on a physical Apple Silicon Mac (M5) running macOS 27.2.1, with an isolated daemon and temporary VM state.

App: `jerboa-desktop-0.1.2-macos-arm64.zip`.

SHA-256: `505b12e52d21ee96b36e69da2ee9156ae22654e335771baf7080bf9f584c0d50`. It matches `native_macos_app.sha256` in the candidate's signed inventory.

- [Machine-readable result](native-macos.json)
- [Test output](native-macos.log)

The script runs the suites listed in the result: start and stop, networks and Compose, statistics, snapshots (including a VM with volumes), and image configuration and host folders. These are functional checks, not throughput benchmarks.

The suites ran from the candidate engine commit plus [#487](https://github.com/JerboaVM/jerboa/pull/487), a test-only change: the snapshot suite expected the daemon's text for two refusals that the CLI of this version makes itself, before pausing the guest (a VM on no Jerboa network, a stopped VM). Without it the suite failed at those two checks; the candidate's binaries are the same in both runs.

An earlier run on this Mac also failed at the first VM start because the temporary directory given to the script had a path longer than the 104 bytes macOS allows for a socket address; with a short temporary directory the candidate passed.

**Not exercised:**
- Jerboa Desktop itself was not opened; only the binaries inside the packaged app were run.

## Linux

The candidate ran the validation suites on the KVM runner: unit, integration and end-to-end, with Spark and the Rust kernel the locks pin.

Beyond the release suites, three candidates of this version were tested by hand on this Mac (arm64, Hypervisor.framework) and on an Ubuntu 26.04 x86_64 host with KVM: every command and flag of the CLI and the daemon, and every official `jerboa/*` image version with its real client. The fixes those rounds found are in this release; this candidate passed a targeted re-check of them and a general regression pass on both machines.

## Windows

The candidate packaged the Desktop installer with the native engine (`jerboad.exe`, Spark, `burrow.exe` and the x86_64 Rust kernel) and checked every piece it carries. The Windows Hypervisor Platform end-to-end suite passed on the candidate engine commit on main.
