# Jerboa v0.1.0

Validation evidence for the images-only `v0.1.0` release. The
[changelog entry](../../../CHANGELOG.md#010---2026-12-23) lists the changes and
notes that `0.1.1`–`0.1.5` installations must reinstall rather than
auto-updating.

Candidate: [51443744367](https://github.com/JerboaVM/jerboa/actions/runs/51443744367).

- Engine: `81e29ef16ec13becf0f0ab006eefbc32e08dbac5`
- Desktop: `9226809c3934a683f2ca6d6ea76f52f4dfee059c`
- Spark: `v0.3.2` (`3f56b618ebf3d049a330103b0e9566196a9e06f1`)
- Rust kernel and `burrow`: `v0.2.2`
- Product: `v0.1.0`

## Native Mac

The candidate app ZIP passed `scripts/release/native-macos.sh` (all 7 checks) on
a physical Apple Silicon Mac (Apple M5) running macOS 27.2.1. The checkout
matched the candidate engine commit, using an isolated daemon and temporary VM
state.

App: `jerboa-desktop-0.1.0-macos-arm64.zip`.

SHA-256: `622634eefd23c391be8ece92b6db5515bd536dae825b4294cee9dd703f9780b3`. It
matches `native_macos_app.sha256` in the candidate's signed inventory.

- [Machine-readable result](native-macos.json)
- [Test output](native-macos.log)

Additional end-to-end verification on the candidate binaries covered:
- CLI surface, removed `pkg`/`ops` errors, volume size validation, and
  `jerboa build` (`from`, `[[copy]]`, `--port`, Node with `pnpm`, Python with
  `pip3` and `manylinux` wheels, Rust with `rust-lld`, Go, Ruby, PHP, `A → B → C`
  layering, and `jerboa import`);
- Jerboa Desktop UI smoke test on macOS ARM64 (`v0.1.0`, zero console errors,
  clean daemon lifecycle);
- Recorded macOS ARM64 upgrade fixture (`internal/upgradetest/testdata/v0.1.0-darwin-arm64/`).

## Linux

The candidate ran the full CI validation on the KVM runner (`validate / Unit Tests`,
`validate / E2E Tests`, `validate / Rust kernel (Spark, KVM)`, `validate / Lint`,
`validate / Release protocol tests`, and `validate / Vulnerability Scan`).

Additional end-to-end verification on the candidate binaries covered:
- Linux x86_64 KVM: full CLI, `jerboa build`, `jerboa import`, official images,
  snapshots, live migration from `0.1.5`, and recorded Linux x86_64 upgrade
  fixture (`internal/upgradetest/testdata/v0.1.0-linux-amd64/`);
- Linux ARM64 KVM: CLI, daemon, Spark `0.3.2` (`kvm`, `aarch64`), `nginx`,
  `redis`, `postgres` with `--seed-image`, and `jerboa build` under `bubblewrap`.

## Windows

The candidate passed `validate / Windows cross-build`,
`validate / Windows unit tests`, and `Package and sign Windows candidate`.

Additional end-to-end verification on a physical Windows 11 Pro x86_64 host with
Windows Hypervisor Platform (WHP) verified:
- `jerboa.exe`, `jerboad.exe`, `spark.exe` (`0.3.2`, `whp`), `burrow.exe`
  (`0.2.2`), and `jkernel` (`0.2.2`);
- `nginx`, `redis`, `postgres` with `--seed-image`, `jerboa build` with `from` +
  `[[copy]]` + `--port`, DNS, WHP `snapshot create`/`restore`, and `compose`;
- silent install and uninstall of `jerboa-desktop-setup-0.1.0.exe` with clean
  teardown.

**Not exercised:**
- Interactive Windows Desktop GUI click-through (verified headless via silent
  install/uninstall and bundled binary checks).
- 24-hour soak and host-reboot durability tests.
