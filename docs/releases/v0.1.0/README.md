# Jerboa v0.1.0

Validation evidence for the images-only `v0.1.0` release. The
[changelog entry](../../../CHANGELOG.md#010---2026-12-23) lists the changes and
notes that `0.1.1`–`0.1.5` installations must reinstall rather than
auto-updating.

Candidate: [52347491263](https://github.com/JerboaVM/jerboa/actions/runs/52347491263).

- Engine: `34bcb5906ad45d99bdc143e75035d40dd5a85bd3`
- Desktop: `b5ebcb0b67fe59b51c340467b86d0b579e0a4778`
- Spark: `v0.3.3` (`a1ab9613aad4de88438668c0f911585d697cbbe9`)
- Rust kernel and `burrow`: `v0.2.4` (`8a252a9e0b02c27be3ae7234200be4e3a6ae2d73`)
- Product: `v0.1.0`

## Native Mac

The candidate app ZIP passed `scripts/release/native-macos.sh` (all 7 checks) on
a physical Apple Silicon Mac (Apple M5) running macOS 27.2.1. The checkout
matched the candidate engine commit, using an isolated daemon and temporary VM
state.

App: `jerboa-desktop-0.1.0-macos-arm64.zip`.

SHA-256: `bc7cf03e5e0b0b8b2253e84668adca82433e545290701f78cdd0fe4d73142ef5`. It
matches `native_macos_app.sha256` in the candidate's signed inventory.

- [Machine-readable result](native-macos.json)
- [Test output](native-macos.log)

Additional end-to-end verification on the assembled candidate binaries on macOS
ARM64 HVF ran `scripts/verify/full-suite.py`: 101 PASS, 0 FAIL, 1 BLOCKED,
1 N/A, with all 6 coverage gates at 100% (`85/85` CLI commands, `214/214`
`(cmd, flag)` pairs, `25/25` `jerboad` flags, `46/46` `unikernel.toml` fields,
`16/16` `compose.yaml` keys, and `9/9` `JERBOA_*` environment variables).

## Linux

The candidate ran the full CI validation on the KVM runner (`validate / Unit Tests`,
`validate / E2E Tests`, `validate / Rust kernel (Spark, KVM)`, `validate / Lint`,
`validate / Release protocol tests`, and `validate / Vulnerability Scan`), plus
the candidate verification gates on the assembled binaries:

- `verify-candidate-linux` (Linux x86_64 KVM, `scripts/verify/full-suite.py`):
  99 PASS, 0 FAIL, 2 BLOCKED, 2 N/A, 6/6 coverage gates at 100%.
- `verify-candidate-linux-arm64` (Linux ARM64 KVM on physical Raspberry Pi,
  `scripts/verify/full-suite.py`): 98 PASS, 0 FAIL, 3 BLOCKED, 2 N/A, 6/6
  coverage gates at 100%.

## Windows

The candidate passed `validate / Windows cross-build`,
`validate / Windows unit tests`, `Package and sign Windows candidate`, and the
candidate verification gate on a physical Windows 11 x86_64 host with Windows
Hypervisor Platform (WHP):

- `verify-candidate-windows` (`scripts/verify/full-suite.py` on the assembled
  Windows candidate binaries, including `jerboa.exe`, `jerboad.exe`,
  `spark.exe` `0.3.3`, `burrow.exe` `0.2.4`, and `jkernel` `0.2.4`): 97 PASS,
  0 FAIL, 3 BLOCKED, 3 N/A, 6/6 coverage gates at 100%.

**Not exercised:**
- Interactive Windows Desktop GUI click-through.
- 24-hour soak and host-reboot durability tests.
