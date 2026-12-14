# Jerboa v0.1.1

Validation evidence. The [changelog entry](../../../CHANGELOG.md#011---2026-12-13) says what changes.

Candidate: [49162048780](https://github.com/JerboaVM/jerboa/actions/runs/49162048780).

- Engine: `0311fa723e6e3e2aa27b4d4c86bb3b1112990231`
- Desktop: `10a63c84ca795ac7b6d68ffade940c9bd580f84e`
- Spark: 0.2.1, `888ad52ea72ad8ac12f0fc9b7994148f51f6ec37` (`spark.lock`)
- Rust kernel and burrow: 0.2.0 (`rust-kernel.lock`)
- Product: `v0.1.1`

## Native Mac

The actual candidate app ZIP passed `scripts/release/native-macos.sh` on a physical Apple Silicon Mac (M5) running macOS 27.2.1, from a checkout of the candidate engine commit, with an isolated daemon and temporary VM state.

App: `jerboa-desktop-0.1.1-macos-arm64.zip`.

SHA-256: `55acec073349fd377648e7fe47cd1c2770fae7afad902234b53cbe9fe29f28d7`. It matches `native_macos_app.sha256` in the candidate's signed inventory.

- [Machine-readable result](native-macos.json)
- [Test output](native-macos.log)

The script runs four suites: start and stop, networks and Compose, statistics, and snapshots (including a VM with volumes). These are functional checks, not throughput benchmarks.

Two earlier runs of this same candidate failed the statistics suite (`guest memory pressure not reflected`) while the Mac had 7% of its memory free and 6 GB in swap: macOS compressed the zero-filled guest pages, so the VMM's resident size grew by 40–65 MB for 192 MiB written. The v0.1.0 app failed the same check on that Mac at that moment. With the memory free again the candidate passed unchanged.

**Not exercised:**
- Jerboa Desktop itself was not opened; only the binaries inside the packaged app were run.

## Linux

The candidate ran the validation suites on the KVM runner: unit, integration and end-to-end, with Spark and the Rust kernel the locks pin. The upgrade tests restore the state v0.1.0 left on Linux and macOS (`internal/upgradetest/testdata/v0.1.0-*`).

Beyond the release suites, before the candidate: every official `jerboa/*` image (31 images, 44 versions), caddy, and the new PostgreSQL 19.0/18.7/17.12 and MySQL 8.4.11 images were built and exercised with their real clients on arm64 (this Mac) and amd64 (KVM, nested); 421 ops packages were rebuilt and booted on amd64 (277 work, up from 222).

## Windows

The candidate packaged the Desktop installer with the native engine (`jerboad.exe`, Spark, `burrow.exe` and the x86_64 Rust kernel) and checked every piece it carries. No VM was started on Windows by this run; the Windows Hypervisor Platform end-to-end suite runs on main.
