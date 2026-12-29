# Jerboa v0.1.0

Validation evidence for the images-only `v0.1.0` release. The
[changelog entry](../../../CHANGELOG.md#010---2026-12-28) lists the changes and
notes that `0.1.1`–`0.1.5` installations must reinstall rather than
auto-updating.

Candidate: [52403656416](https://github.com/JerboaVM/jerboa/actions/runs/52403656416).

- Engine: `2112e41fe091e17027783b6c6ce18a7451fcf510`
- Desktop: `b5ebcb0b67fe59b51c340467b86d0b579e0a4778`
- Spark: `v0.3.3` (`a1ab9613aad4de88438668c0f911585d697cbbe9`)
- Rust kernel and `burrow`: `v0.2.4` (`8a252a9e0b02c27be3ae7234200be4e3a6ae2d73`)
- Product: `v0.1.0`

## Verification suite coverage (`scripts/verify/full-suite.py`)

All four platforms ran `scripts/verify/full-suite.py --profile full` (103
checks, 6 coverage gates) against the assembled binaries of candidate
`52403656416`. Passing runs exercise:

- Full CLI surface (`85/85` commands, `214/214` `(cmd, flag)` pairs), removed
  `pkg`/`ops` errors, `jerboad` flags (`25/25`) including SQLite/file stores,
  TCP auth, metrics/UI/trace observability, and `JERBOA_*` environment
  variables (`9/9`);
- `unikernel.toml` (`46/46` keys) and `jerboa build`: `from`, `[[copy]]`,
  `--port`, multi-stage `[[stages.copy_from]]`, `A → B → C` inheritance, Go,
  Python 3.12, plus Rust (`rust-lld` in sandbox) and Node.js (`pnpm`
  auto-detect and `--package-manager` precedence) where host toolchains are
  installed;
- `jerboa import` (all 16 CLI flags, secret filtering, `--import-secret-env`,
  and SBOM generation where Docker is available);
- Official images (`nginx`, `redis`, `valkey`, `memcached`, `nats`, `postgres`
  with `--seed-image` and secret non-leak checks, and `mysql` multi-service
  stack);
- Volumes (4 MiB minimum size validation, `:copy`, `--seed-image`), virtio-9p
  shared folders (RW/`:ro`), `compose.yaml` (`16/16` keys), private networks
  and DNS, snapshots (`create`/`restore`/rollback), and daemon crash recovery.

Recorded upgrade fixtures (`internal/upgradetest/testdata/v0.1.0-darwin-arm64/`
and `internal/upgradetest/testdata/v0.1.0-linux-amd64/`) are exercised on this
candidate by `validate / Unit Tests`.

## Native Mac

The candidate app ZIP passed `scripts/release/native-macos.sh` (all 7 checks) on
a physical Apple Silicon Mac (Apple M5) running macOS 27.2.1. The checkout
matched the candidate engine commit, using an isolated daemon and temporary VM
state.

App: `jerboa-desktop-0.1.0-macos-arm64.zip`.

SHA-256: `f2050995fb8d39767b9a056867994352889bf5b7c4a300597974140b1b5d3be5`. It
matches `native_macos_app.sha256` in the candidate's signed inventory.

- [Machine-readable result](native-macos.json)
- [Test output](native-macos.log)

Note on `start_vs_restore_exactly_one_incarnation` in `native-macos.log`: the
test intentionally races `VM.Start` against `Snapshot.Restore` on the stopped
VM ID. By design (`scripts/test-jerboa-snapshots.py`), `VM.Start` on a stopped
VM performs a normal boot with a replacement VM ID; in this run `VM.Start` won
the race and returned the replacement ID (`d5ed9bf80636`), so the losing
`Snapshot.Restore` against the superseded ID (`61faabf072a9`) failed cleanly
with `vm "61faabf072a9" not found` while leaving exactly one running
incarnation. No daemon or Go code changed between candidates `52347491263` and
`52403656416`.

Additional end-to-end verification on the assembled candidate binaries on macOS
ARM64 HVF ran `scripts/verify/full-suite.py --profile full`:
- **101 PASS · 0 FAIL · 1 BLOCKED · 1 N/A**, all 6/6 coverage gates at 100%
  (including Rust `aarch64-unknown-linux-musl` + `rust-lld` in `sandbox-exec`,
  Node.js + `pnpm`, Python 3.12, Go, `jerboa daemon` lifecycle, snapshots,
  shared folders, `compose`, official images, and `install.sh` argument
  validation).
- **BLOCKED (1):** row 66 (`jerboa import` live Docker build — Docker Desktop
  socket lives under the real `$HOME`, unreachable in the isolated verification
  `$HOME`; all 16 CLI flags validated).
- **N/A (1):** row 97 (Windows-only `CREATE_NO_WINDOW` console-window check).

## Linux

The candidate ran the full CI validation on the KVM runner (`validate / Unit Tests`,
`validate / E2E Tests`, `validate / Rust kernel (Spark, KVM)`, `validate / Lint`,
`validate / Release protocol tests`, and `validate / Vulnerability Scan`), plus
two candidate verification gates on the assembled binaries:

- **`verify-candidate-linux` (Linux x86_64 KVM):** **99 PASS · 0 FAIL · 2
  BLOCKED · 2 N/A**, 6/6 coverage gates at 100% (including live Docker
  `jerboa import`, official images, `jerboa build`, snapshots, shared folders,
  `compose`, and SIGKILL recovery).
  - **BLOCKED (2):** row 80 (Rust `x86_64-unknown-linux-musl` target not
    installed on runner), row 81 (`pnpm` not installed on runner).
  - **N/A (2):** row 50 (`jerboa daemon` start/stop subcommands; Linux uses
    `systemd`), row 97 (Windows-only `CREATE_NO_WINDOW`).
- **`verify-candidate-linux-arm64` (Linux ARM64 KVM on physical Raspberry Pi):**
  **98 PASS · 0 FAIL · 3 BLOCKED · 2 N/A**, 6/6 coverage gates at 100%
  (including `jerboa build` under `bubblewrap`, official images, snapshots,
  shared folders, `compose`, and SIGKILL recovery).
  - **BLOCKED (3):** row 66 (`jerboa import` live Docker build disabled via
    `JERBOA_VERIFY_NO_DOCKER=1`; all 16 CLI flags validated), row 80 (Rust
    `aarch64-unknown-linux-musl` target not installed on runner), row 81
    (`pnpm` not installed on runner).
  - **N/A (2):** row 50 (`jerboa daemon` start/stop subcommands; Linux uses
    `systemd`), row 97 (Windows-only `CREATE_NO_WINDOW`).

## Windows

The candidate passed `validate / Windows cross-build`,
`validate / Windows unit tests`, `Package and sign Windows candidate`, and the
candidate verification gate on a physical Windows 11 x86_64 host with Windows
Hypervisor Platform (WHP):

- **`verify-candidate-windows` (Windows x86_64 WHP):** **97 PASS · 0 FAIL · 3
  BLOCKED · 3 N/A**, 6/6 coverage gates at 100% on the assembled `jerboa.exe`,
  `jerboad.exe`, `spark.exe` (`0.3.3`), `burrow.exe` (`0.2.4`), and `jkernel`
  (`0.2.4`) binaries (including row 97 `CREATE_NO_WINDOW` with zero spawned
  console windows, multi-stage `[[stages.copy_from]]` preserving POSIX `0755`,
  official images, WHP snapshots, virtio-9p shared folders, and `compose`).
  - **BLOCKED (3):** row 66 (`jerboa import` live Docker build — Docker daemon
    not running on host; all 16 CLI flags validated), row 80 (Rust
    `x86_64-unknown-linux-musl` target not installed on host), row 81 (`pnpm`
    not installed on host).
  - **N/A (3):** row 14 (`jerboad --runtime-dir` live VM re-adoption across
    daemon restart; on Windows VMs stop with the daemon), row 67 (`install.sh`
    POSIX installer), row 92 (POSIX `SIGKILL` mid-build recovery).

## Not exercised on candidate `52403656416`

- Platform-specific BLOCKED and N/A rows listed above (each BLOCKED check
  passed on at least one other platform on this same candidate: live Docker
  `jerboa import` passed on Linux x86_64 KVM; Rust `musl` + `rust-lld` and
  Node.js + `pnpm` passed on macOS ARM64 HVF).
- Interactive macOS and Windows Desktop GUI click-through, and silent
  install/uninstall of `jerboa-desktop-setup-0.1.0.exe` (exercised on prior
  candidate `51443744367`; `52403656416` verified packaged app signatures and
  bundled binaries via `native-macos.sh` and `Package and sign Windows
  candidate`).
- Live migration from `0.1.5` (installations on `0.1.1`–`0.1.5` reinstall
  rather than auto-update).
- 24-hour soak and host-reboot durability tests.
