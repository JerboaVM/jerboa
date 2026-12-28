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
                    self.assertEqual(h.env["HOME"], str(h.home))
                finally:
                    h.cleanup()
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
        self.assertTrue(parse_spark_capabilities_snapshots('{"snapshots": true, "gic": "v3"}'))
        self.assertFalse(parse_spark_capabilities_snapshots('{"snapshots": true, "gic": "v2"}'))
        self.assertFalse(parse_spark_capabilities_snapshots('{"snapshots": false}'))
        self.assertTrue(parse_spark_capabilities_snapshots('not-json'))


if __name__ == "__main__":
    unittest.main()
