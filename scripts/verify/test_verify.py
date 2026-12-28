"""Unit tests for the scripts/verify/ harness and CLI entry point."""

from __future__ import annotations

import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

VERIFY_DIR = Path(__file__).resolve().parent
if str(VERIFY_DIR) not in sys.path:
    sys.path.insert(0, str(VERIFY_DIR))

from harness import (  # noqa: E402
    COMPOSE_REQUIRED_KEYS,
    ENV_REQUIRED_VARS,
    Harness,
    TOML_REQUIRED_KEYS,
    parse_spark_capabilities_snapshots,
)


class TestVerifyHarness(unittest.TestCase):
    def test_full_suite_help_parses_cleanly(self):
        proc = subprocess.run(
            [sys.executable, str(VERIFY_DIR / "full-suite.py"), "--help"],
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("--profile", proc.stdout)
        self.assertIn("quick", proc.stdout)
        self.assertIn("full", proc.stdout)

    def test_next_port_returns_distinct_valid_ephemeral_ports(self):
        with tempfile.TemporaryDirectory() as d:
            tmp = Path(d)
            h = Harness(bin_dir=tmp / "bin", out_dir=tmp / "out", platform_label="unit-test")
            try:
                ports = [h.next_port() for _ in range(10)]
                self.assertEqual(len(set(ports)), 10)
                for p in ports:
                    self.assertGreater(p, 0)
                    self.assertLessEqual(p, 65535)
            finally:
                h.cleanup()

    def test_custom_tmpdir_env_on_non_mac(self):
        with tempfile.TemporaryDirectory() as d:
            tmp = Path(d)
            custom = tmp / "custom-tmp"
            custom.mkdir()
            prev = os.environ.get("JERBOA_VERIFY_TMPDIR")
            os.environ["JERBOA_VERIFY_TMPDIR"] = str(custom)
            try:
                h = Harness(bin_dir=tmp / "bin", out_dir=tmp / "out", platform_label="unit-test")
                try:
                    if not h.is_mac:
                        self.assertEqual(h.work.parent.resolve(), custom.resolve())
                    self.assertTrue(h.home.is_dir())
                    self.assertTrue(h.tmp.is_dir())
                    self.assertTrue(h.sock_dir.is_dir())
                    if not h.is_win:
                        self.assertLess(len(str(h.sock_dir)), 40)
                    self.assertEqual(h.env["HOME"], str(h.home))
                    sock_dir = h.sock_dir
                finally:
                    h.cleanup()
                if not h.is_win:
                    self.assertFalse(sock_dir.exists())

                # If Harness.__init__ fails after creating work/sock_dir, neither leaks.
                created = []
                real_mkdtemp = tempfile.mkdtemp

                def tracking_mkdtemp(*args, **kwargs):
                    p = real_mkdtemp(*args, **kwargs)
                    created.append(Path(p))
                    return p

                from unittest import mock

                with (
                    mock.patch("harness.tempfile.mkdtemp", side_effect=tracking_mkdtemp),
                    mock.patch("harness.MockRegistryServer", side_effect=RuntimeError("bind failed")),
                ):
                    with self.assertRaisesRegex(RuntimeError, "bind failed"):
                        Harness(bin_dir=tmp / "bin", out_dir=tmp / "out", platform_label="unit-test")
                self.assertTrue(created)
                for leaked in created:
                    self.assertFalse(leaked.exists(), f"temp dir leaked on __init__ failure: {leaked}")
            finally:
                if prev is None:
                    os.environ.pop("JERBOA_VERIFY_TMPDIR", None)
                else:
                    os.environ["JERBOA_VERIFY_TMPDIR"] = prev

    def test_write_reports_quick_and_full_gates(self):
        with tempfile.TemporaryDirectory() as d:
            tmp = Path(d)
            out = tmp / "out"
            h = Harness(bin_dir=tmp / "bin", out_dir=out, platform_label="unit-test")
            try:
                h.add_row("CLI", "version", "smoke", "PASA", "jerboa version", "0.1.0")
                h.write_reports(None, profile="quick")
                summary = json.loads((out / "summary.json").read_text(encoding="utf-8"))
                self.assertEqual(summary["profile"], "quick")
                self.assertIsNone(summary["gates"])
                self.assertEqual(summary["counts"]["PASA"], 1)
                self.assertEqual(summary["counts"]["FALLA"], 0)
                self.assertIn("quick", (out / "MATRIX.md").read_text(encoding="utf-8"))

                # Missing coverage keys should fail the coverage gate.
                h.discovered_cmds = {"version": {"--help"}}
                h.discovered_daemon_flags = {"--host"}
                ok_before, gates_before = h.run_coverage_gates()
                self.assertFalse(ok_before)
                self.assertIn("version", gates_before["cli_commands"]["missing"])

                # Covering every discovered and required item should pass all 6 gates.
                h.covered_cmds = {"version"}
                h.covered_cmd_flags = {("version", "--help")}
                h.covered_daemon_flags = {"--host"}
                h.covered_toml = set(TOML_REQUIRED_KEYS)
                h.covered_compose = set(COMPOSE_REQUIRED_KEYS)
                h.covered_env = set(ENV_REQUIRED_VARS)
                ok_after, gates_after = h.run_coverage_gates()
                self.assertTrue(ok_after)
                h.write_reports(gates_after, profile="full")
                summary_full = json.loads((out / "summary.json").read_text(encoding="utf-8"))
                self.assertEqual(summary_full["profile"], "full")
                self.assertEqual(summary_full["gates"]["cli_commands"]["missing"], [])
                self.assertEqual(summary_full["gates"]["toml_keys"]["missing"], [])
            finally:
                h.cleanup()

    def test_parse_spark_capabilities_snapshots(self):
        # Captured real `spark --capabilities` output from Spark 0.3.x on ARM64.
        real_arm64_gicv3 = (
            '{"api_version":"1.0","arch":"aarch64","backend":"hvf","boot_protocols":["elf"],'
            '"contract":1,"gic":"v3","isolation":"seatbelt","max_drives":8,"max_shared_folders":8,'
            '"max_vcpus":8,"memory_mib":[64,8192],"memory_reclaim":true,'
            '"network_backends":["slirp","unix-stream"],"peer_control":false,'
            '"profiles":["v1","legacy"],"program_exit_code":true,"public_egress":true,'
            '"shared_folders":true,"slirp_mtu_max":9000,"vmm_build_id":"spark-0.3.3-macos-aarch64"}'
        )
        real_arm64_gicv2 = real_arm64_gicv3.replace('"gic":"v3"', '"gic":"v2"').replace('"backend":"hvf"', '"backend":"kvm"')
        real_x86_64 = '{"api_version":"1.0","arch":"x86_64","backend":"kvm","max_vcpus":8,"shared_folders":true}'
        self.assertTrue(parse_spark_capabilities_snapshots(real_arm64_gicv3))
        self.assertFalse(parse_spark_capabilities_snapshots(real_arm64_gicv2))
        self.assertTrue(parse_spark_capabilities_snapshots(real_x86_64))
        # Only aarch64 + gic=v2 relaxes snapshot create/restore; generic
        # snapshots:false or non-ARM64 gic:v2 must NOT weaken the gate.
        self.assertTrue(parse_spark_capabilities_snapshots('{"arch":"x86_64","gic":"v2"}'))
        self.assertTrue(parse_spark_capabilities_snapshots('{"arch":"aarch64","gic":"v3","snapshots":false}'))
        self.assertTrue(parse_spark_capabilities_snapshots('not-json'))

    def test_gicv2_snapshot_refusal_assertion(self):
        from suite_cli import _run_lifecycle_snapshots, assert_gicv2_snapshot_refusal, run_import_and_install_sh

        assert_gicv2_snapshot_refusal(1, "", "error: this host gives VMs a GICv2 interrupt controller")
        # Unexpected success or unrelated error must fail the assertion.
        with self.assertRaises(AssertionError):
            assert_gicv2_snapshot_refusal(0, "ok", "")
        with self.assertRaises(AssertionError):
            assert_gicv2_snapshot_refusal(1, "", "error: connection refused")

        # Exercise _run_lifecycle_snapshots on both GICv3 (supported) and GICv2 (refusal) paths.
        with tempfile.TemporaryDirectory() as d:
            tmp = Path(d)
            h = Harness(bin_dir=tmp / "bin", out_dir=tmp / "out", platform_label="unit-test")
            try:
                calls = []

                def fake_run_gicv3(cmd, **_kw):
                    calls.append(cmd[1:])
                    return (0, "ok", "")

                h.snapshots_supported = True
                h.run = fake_run_gicv3
                h.http_wait = lambda _url: (200, "ok")
                _run_lifecycle_snapshots(h, 8080)
                self.assertIn(["snapshot", "create", "vm-lif", "slif"], calls)
                self.assertIn(["snapshot", "restore", "vm-lif", "slif", "--discard-volume-changes"], calls)

                calls.clear()

                def fake_run_gicv2(cmd, **_kw):
                    calls.append(cmd[1:])
                    if cmd[1:3] == ["snapshot", "create"]:
                        return (1, "", "this host gives VMs a GICv2 interrupt controller")
                    if cmd[1:3] in (["snapshot", "inspect"], ["snapshot", "restore"]):
                        return (1, "", "snapshot not found")
                    return (0, "ok", "")

                h.snapshots_supported = False
                h.run = fake_run_gicv2
                _run_lifecycle_snapshots(h, 8080)
                self.assertIn(["snapshot", "create", "vm-lif", "slif"], calls)
                self.assertIn(["snapshot", "ls"], calls)

                # Exercise JERBOA_VERIFY_NO_DOCKER=1 in run_import_and_install_sh:
                # docker must never be called, while all 16 import flags are passed.
                imp_calls = []

                def fake_run_no_docker(cmd, **_kw):
                    imp_calls.append(cmd)
                    self.assertNotEqual(cmd[0], "docker", "docker must not be invoked when JERBOA_VERIFY_NO_DOCKER=1")
                    return (1, "", "image not found")

                h.run = fake_run_no_docker
                prev = os.environ.get("JERBOA_VERIFY_NO_DOCKER")
                os.environ["JERBOA_VERIFY_NO_DOCKER"] = "1"
                try:
                    run_import_and_install_sh(h)
                finally:
                    if prev is None:
                        os.environ.pop("JERBOA_VERIFY_NO_DOCKER", None)
                    else:
                        os.environ["JERBOA_VERIFY_NO_DOCKER"] = prev
                self.assertTrue(any(c[1:2] == ["import"] and "--import-secret-env" in c for c in imp_calls))
                self.assertTrue(any(r.status == "BLOQUEADO" and "JERBOA_VERIFY_NO_DOCKER=1" in r.summary for r in h.rows))
            finally:
                h.cleanup()

    def test_probe_snapshots_handles_timeout_without_crashing(self):
        from unittest import mock

        with tempfile.TemporaryDirectory() as d:
            tmp = Path(d)
            bin_dir = tmp / "bin"
            bin_dir.mkdir()
            fake_spark = bin_dir / ("spark.exe" if os.name == "nt" else "spark")
            fake_spark.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            with mock.patch("harness.subprocess.run", side_effect=subprocess.TimeoutExpired(["spark"], 10)):
                h = Harness(bin_dir=bin_dir, out_dir=tmp / "out", platform_label="unit-test")
                try:
                    self.assertTrue(h.snapshots_supported)
                finally:
                    h.cleanup()

    def test_resolve_windows_icacls_grant_id(self):
        import io
        from unittest import mock
        from suite_cli import resolve_windows_icacls_grant_id

        with tempfile.TemporaryDirectory() as d:
            tmp = Path(d)
            h = Harness(bin_dir=tmp / "bin", out_dir=tmp / "out", platform_label="unit-test")
            try:
                # Regular Windows user
                h.run = lambda _cmd, **_kw: (0, '"HOST\\runner","S-1-5-21-100-200-1001"\r\n', "")
                self.assertEqual(resolve_windows_icacls_grant_id(h), "*S-1-5-21-100-200-1001")

                # Localized Windows service account (Spanish NETWORK SERVICE)
                h.run = lambda _cmd, **_kw: (0, '"NT AUTHORITY\\Servicio de red","S-1-5-20"\r\n', "")
                self.assertEqual(resolve_windows_icacls_grant_id(h), "*S-1-5-20")

                # Failed or malformed whoami logs fallback and returns USERNAME
                for fake_res in [(1, "", "access denied"), (0, "unexpected-output\n", "")]:
                    h.run = lambda _cmd, res=fake_res, **_kw: res
                    stderr_buf = io.StringIO()
                    with mock.patch.dict(os.environ, {"USERNAME": "fallback-user"}), mock.patch("sys.stderr", stderr_buf):
                        self.assertEqual(resolve_windows_icacls_grant_id(h), "fallback-user")
                    self.assertIn("falling back to USERNAME='fallback-user'", stderr_buf.getvalue())
            finally:
                h.cleanup()


if __name__ == "__main__":
    unittest.main()
