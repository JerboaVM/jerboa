# Jerboa v0.1.2

This page holds the validation evidence for v0.1.2. The [changelog entry](../../../CHANGELOG.md#012---2026-12-16) lists what changed.

Candidate: [49831776946](https://github.com/JerboaVM/jerboa/actions/runs/49831776946).

- Engine: `32b1ffd1f84104df8b3e0db41f4214eccce06255`
- Desktop: `b6e772983d1b1f029da68ed743cc2199aa2b01ae`
- Spark: 0.3.0, `6eea8e98f22d0ba79441d93b9b81cddabb2ca18f` (`spark.lock`)
- Rust kernel and burrow: 0.2.0 (`rust-kernel.lock`)
- Product: `v0.1.2`

## Native Mac

The candidate app ZIP passed `scripts/release/native-macos.sh` on a physical Apple Silicon Mac (M5) running macOS 27.2.1. The run used a checkout of the candidate engine commit, an isolated `HOME`, a daemon of its own and temporary VM state.

App: `jerboa-desktop-0.1.2-macos-arm64.zip`.

SHA-256: `d5251876f68b593517ab1f7cd71bb3e1af9e73bf88d2b7f92bc084e8be688576`. It matches `native_macos_app.sha256` in the candidate's signed inventory.

- [Machine-readable result](native-macos.json)
- [Test output](native-macos.log)

The script runs these suites:

- start and stop;
- networks and Compose;
- statistics;
- snapshots, including a VM with volumes;
- the end-to-end scenarios of what a run puts in the VM's files: configuration templates, database initialization failures, `-v DIR:/path:copy` and live shared folders.

The shared-folder scenarios passed on Hypervisor.framework with Spark 0.3.0. They covered both directions of read-write, `:ro`, escapes, snapshot refusal, the folder outliving the VM, and Compose. These are functional checks, not throughput benchmarks.

**Not exercised:**

- Jerboa Desktop itself was not opened; only the binaries inside the packaged app were run.
- The script did not set `JERBOA_E2E_DB=1`, so it did not run the PostgreSQL and MySQL initialization against real servers on the Mac. The Linux nightly ran them.

## Linux

The candidate ran the validation suites on the KVM runner, with the Spark and Rust kernel that the locks pin:

- unit, integration and end-to-end tests;
- the upgrade tests, which restore the state v0.1.0 and v0.1.1 left on Linux and macOS (`internal/upgradetest/testdata/v0.1.*`).

The nightly suite on main ([49802335540](https://github.com/JerboaVM/jerboa/actions/runs/49802335540), at `89341a29`) ran PostgreSQL and MySQL initialization against real servers (`JERBOA_E2E_DB=1`).

## Windows

The candidate packaged the Desktop installer (`jerboa-desktop-setup-0.1.2.exe`) with the native engine and checked every piece it carries: `jerboad.exe`, Spark, `burrow.exe` and the x86_64 Rust kernel.

The Windows Hypervisor Platform end-to-end suite passed on the self-hosted WHP runner ([49857120574](https://github.com/JerboaVM/jerboa/actions/runs/49857120574)) at `7ed1837b`. That commit differs from the candidate's only in `.github/workflows/windows-e2e.yml` and its workflow test (#476), so the engine code is the same. The suite covered:

- attach, Compose and published ports;
- network isolation and DNS forwarding limits;
- the daemon or the VMM killed mid-operation, and damaged state files;
- snapshots with volumes;
- templates, the database initialization failures and `:copy`;
- refusal of shared folders, which Spark does not offer on Windows.
