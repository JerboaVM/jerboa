# Changelog

What changed in each version of Jerboa (the `jerboa` CLI, the `jerboad`
daemon and the Spark hypervisor and Rust kernel they ship with), written for
people who use it.

The format follows
[Keep a Changelog 1.1.0](https://keepachangelog.com/en/1.1.0/). Each version
leads with the changes that can affect an existing setup and what to do about
them. Numbers such as (#532) are pull requests of
[JerboaVM/jerboa](https://github.com/JerboaVM/jerboa/pulls?q=is%3Apr+is%3Amerged).
Dates are the UTC day a version was published on the signed stable channel,
`https://releases.jerboa.dev`; [`docs/releases/`](docs/releases/) holds the
validation evidence of each one.

Jerboa restarted at 0.1.0 as an images-only release on Spark and the Rust
kernel. Earlier releases (the C-kernel line up to 0.64.0 and the initial
0.1.0–0.1.5 builds that included `jerboa pkg` and the `ops` catalog) are
archived in git history. Installations of 0.1.1–0.1.5 do not auto-update to
this 0.1.0 release and must reinstall.

## [Unreleased]

## [0.1.0] - 2026-12-29

### Added

- **Images-only workflow: `from`, `--from`, and `[[copy]]` (#528, #529).**
  `unikernel.toml` accepts a top-level `from = "<image>"` field and `[[copy]]`
  rules (`src`, `dst`), and `jerboa build` accepts `--from`, `--verify`, and
  `--identity`. Builds inherit the base image's filesystem, program,
  arguments, environment, user, working directory, fork limit, memory, CPUs,
  ports and minimum disk size, letting the project override any of them, and
  record the base image digest in the manifest and CycloneDX SBOM.
- **Import Docker images directly with `jerboa import` (#530).**
  `jerboa import <docker-image> --name <name>[:<tag>]` extracts the program
  ELF binary and its shared-library closure from a Docker image and builds a
  runnable Jerboa image in the daemon's store, skipping secret-looking Docker
  environment variables by default (`--import-secret-env` to include them) and
  recording Docker provenance in the CycloneDX SBOM.
- **Seed volumes from Jerboa images (#530).**
  `jerboa volume create <name> --seed-image <image> [--src <path>]` and
  `jerboa volume seed <name> --image <image> [--src <path>]` populate a volume
  from an image (or an in-image subtree) while preserving per-file UID/GID
  ownership and POSIX modes.
- **Official runtime base images and MongoDB (#531).**
  Added build recipes and SBOM `[program] name`/`version` metadata for
  Node.js (`jerboa/node:24`, `22`), Python (`jerboa/python:3.14`, `3.13`,
  `3.12`), Ruby (`jerboa/ruby:3.4`, `3.3`), PHP (`jerboa/php:8.4`, `8.3`),
  and MongoDB Community Server (`jerboa/mongodb:9.0`, `8.3`, SSPL-1.0 with
  upstream license notices preserved).
- **Spark hypervisor (0.3.3) and Rust kernel + `burrow` (0.2.5) (#533, #543, #547).**
  Every VM on Linux (KVM, x86_64 and ARM64), macOS Apple Silicon
  (Hypervisor.framework), and Windows (WHP) runs Jerboa's Rust kernel on
  Spark. `burrow 0.2.5` includes POSIX PAX/USTAR `export` and
  `mkfs --from-tar` (preserving per-file ownership, modes, symlinks and hard
  links identically across all platforms). The 0.2.5 Rust kernel adds dynamic
  per-thread/per-process CPU clock IDs and `/sys/devices/system/cpu/*`,
  `/proc/cpuinfo`, `/proc/stat`, and `/proc/meminfo` topology files (required
  by MongoDB 8.x/9.x and tcmalloc), ensures scaled TCP receive-window rounding
  down to 128-byte units never pulls `rcv_adv` backwards, adds ARMv8
  `dsb ishst`/`isb` page-table barriers fixing an intermittent early-boot
  Level-3 translation fault on Cortex-A72 (Raspberry Pi ARM64 KVM), makes
  `O_SYNC`/`O_DSYNC`/`O_DIRECT` writes durable, implements or honestly refuses
  previously silent syscalls and socket/memory options (`pwrite`/`pwritev`
  with `O_APPEND`, `SO_SNDTIMEO`/`SO_RCVTIMEO`/`TCP_USER_TIMEOUT`,
  `MADV_WIPEONFORK`/`MADV_DONTFORK`, `fallocate`, `setrlimit`/`RLIMIT_NOFILE`,
  `inotify`, `recvmsg`/`sendmsg` ancillary data, `flock` on shared folders),
  fixes lost signals on `fork` unblock, and masks legacy x86 PIC interrupts
  during early boot. Spark `0.3.3` suppresses console allocation for its
  broker, supervisor, and user-mode networking child processes on Windows.
- **Node.js package manager selection, Python `pip3` fallback, and Rust automatic cross-linker (#536, #537).**
  `jerboa build` supports `npm`, `pnpm`, `yarn` (Classic and Berry), and `bun`
  for `lang = "node"` via `--package-manager`, `[build] package_manager`,
  `package.json`'s `packageManager` field, lockfiles, or the first available
  manager in `PATH`, with per-project sandboxed caches. `lang = "python"`
  falls back from `pip` to `pip3`, `python3 -m pip`, and `python -m pip` when
  installing `requirements.txt`. `lang = "rust"` cross-builds automatically
  pick `<arch>-linux-musl-gcc` or fall back to Rust's bundled `rust-lld` when
  no linker is configured.
- **Live host folder sharing (`virtio-9p`) on Windows (#541).**
  `jerboad` verifies local Unix-socket peer identity on Windows via
  `SIO_AF_UNIX_GETPEERPID` and token SID matching, enabling `-v <dir>:<guest>`
  live shared folders (`RW` and `:ro`) on Windows Hypervisor Platform (WHP).
  Because `jerboad` runs unprivileged as the logged-in user, a same-SID local
  peer may mount any directory accessible to that user (matching Unix
  `uid == os.Getuid()`), while cross-user and TCP clients are refused.
- **Linux ARM64 daemon releases and `install.sh` support (#546, #550).**
  `jerboad-linux-arm64` is published alongside the Linux ARM64 CLI in the
  signed release manifest and verified by the ARM64 KVM release gate, and
  `scripts/install.sh` installs Jerboa on Linux `aarch64`/`arm64` hosts with
  pinned `aarch64` Spark, kernel, and `burrow` assets.
- **Two-tier exhaustive verification suite (`scripts/verify/`) (#541, #545, #548).**
  Added modular CLI, `unikernel.toml`, `compose.yaml`, networking, shared
  folders, and E2E verification (`--profile quick` for offline PR gates and
  `--profile full` with 100% coverage gates for nightly, Linux ARM64 KVM,
  Windows WHP, and all 3 release-candidate runners: Linux x86_64 KVM,
  Linux ARM64 KVM, and Windows WHP).

### Changed

- **Node and Python builds default to official base images (#532).**
  Building a Node or Python project without an explicit `from` selects the
  matching `jerboa/node:<version>` (default `22`) or
  `jerboa/python:<version>` (default `3.12`) base image automatically, pulling
  it from the registry when not already cached locally.
- **Existing 0.1.1–0.1.5 installations must reinstall.**
  Because `release.IsNewer` (and Desktop's updater) compares semantic versions,
  0.1.1–0.1.5 installations treat `v0.1.0` as not newer and do not prompt for
  or apply an upgrade automatically; reinstall 0.1.0 directly. Existing VMs,
  images and volumes on disk remain readable.
- **Volume creation validates Burrow size limits upfront (#536).**
  `jerboa volume create --size`, `Volume.Create`, and Compose volume `size`
  now reject negative sizes (previously defaulted to `1 GiB` in the store),
  sizes smaller than `4 MiB`, or sizes not a multiple of `4096` bytes
  immediately instead of creating an unusable disk that fails at VM start.
- **`jerboa build --port` overrides `[run] ports` (#536).**
  Passing `--port <n>` on `jerboa build` validates `1–65535` and records
  `<n>:<n>` in the image manifest, overriding `[run] ports` from
  `unikernel.toml` and any inherited base-image ports.

### Removed

- **Removed `jerboa pkg`, the `ops` catalog, and package flags/keys (#532).**
  `jerboa pkg` (all 8 subcommands), `build --pkg` / `--pkg-source`,
  `[build] pkgs` / `pkg_source`, `volume create --seed-pkg`, and
  `volume seed --pkg` have been removed. Invoking any removed command, flag,
  or `unikernel.toml` key fails cleanly with a migration message pointing to
  its image-based replacement (`from` / `--from`, `jerboa import`,
  `lang = "raw"` + `[[copy]]`, `--seed-image` / `--image`). All examples under
  `examples/` have been migrated to images.

### Fixed

- **Slow disk flush on exit no longer fails a VM run on Linux (#526).**
  `jerboad` now waits for Spark to finish flushing guest disks after the
  program exits instead of treating a slow flush as a crashed VMM.
- **Node.js builds without `package.json` no longer require `npm` on the host.**
  `NodeDriver.Build` now skips `npm install` when the project has no
  `package.json`, letting zero-dependency Node scripts build cleanly on hosts
  without `npm` installed.
- **No stray console windows or Windows Terminal tabs on Windows (#540, #541, #543).**
  `jerboa daemon start` spawns `jerboad.exe` with `CREATE_NO_WINDOW`, `jerboad`
  launches `spark.exe`, `burrow.exe`, and host build/Docker subprocesses with
  `CREATE_NO_WINDOW` and `HideWindow`, and Spark `0.3.3` hides console windows
  for its child processes, preventing Windows 11 from opening blank terminal
  tabs during daemon or VM operations.
- **Multi-stage `[[stages.copy_from]]` executable permissions on Windows (#546).**
  Compiled stage binaries copied via `[[stages.copy_from]]` now carry explicit
  `0755` POSIX permissions through the build context tar, daemon extraction,
  and `burrow mkfs --from-tar`, instead of losing execute bits to Windows NTFS
  (`mode 666`).

[Unreleased]: https://github.com/JerboaVM/jerboa/compare/main...HEAD
[0.1.0]: https://github.com/JerboaVM/jerboa/tree/main/docs/releases/v0.1.0
