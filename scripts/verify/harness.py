"""
Motor central de la suite de verificación 100% exhaustiva de Jerboa.

Provee:
  - Aislamiento completo (HOME/USERPROFILE, TMPDIR corto, socket propio).
  - 4 Coverage Gates automáticos:
      1. 100% de comandos y pares (comando, flag) descubiertos en `jerboa --help`.
      2. 100% de flags descubiertos en `jerboad --help`.
      3. 100% de claves de `unikernel.toml` y `compose.yaml`.
      4. 100% de variables de entorno `JERBOA_*`.
  - Servidor HTTP mock local para pruebas reales (rc=0) de `registry pat`,
    `registry repo`, `JERBOA_RELEASE_BASE` y `push`, sin tocar nunca producción.
  - Generador de `MATRIX.md` (una fila granular por caso) y `summary.json`.
"""

from __future__ import annotations

import http.server
import json
import os
import platform
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from dataclasses import dataclass
from pathlib import Path
from typing import Callable


TOML_REQUIRED_KEYS = {
    "from",
    "build.lang",
    "build.entrypoint",
    "build.args",
    "build.run",
    "build.disk_size",
    "build.layout",
    "build.include",
    "build.dirs",
    "build.install_scripts",
    "build.package_manager",
    "build.sandbox",
    "build.network",
    "run.memory",
    "run.cpus",
    "run.ports",
    "env",
    "program.path",
    "program.args",
    "program.user",
    "program.cwd",
    "program.fork",
    "program.name",
    "program.version",
    "copy.src",
    "copy.dst",
    "stages.name",
    "stages.lang",
    "stages.entrypoint",
    "stages.args",
    "stages.copy_from.stage",
    "stages.copy_from.src",
    "stages.copy_from.dst",
    "templates.files",
    "templates.vars.default",
    "templates.vars.required",
    "templates.vars.secret",
    "templates.vars.multiline",
    "templates.vars.pattern",
    "templates.vars.description",
    "init.engine",
    "init.data",
    "init.port",
    "init.user",
    "init.password",
    "init.database",
}

COMPOSE_REQUIRED_KEYS = {
    "networks.subnet",
    "volumes.size",
    "services.image",
    "services.memory",
    "services.cpus",
    "services.ports",
    "services.networks",
    "services.aliases",
    "services.environment.map",
    "services.environment.list",
    "services.volumes.named",
    "services.volumes.shared_folder",
    "services.depends_on.service_started",
    "services.depends_on.service_healthy",
    "services.health_check",
    "services.restart",
}

ENV_REQUIRED_VARS = {
    "JERBOA_HOST",
    "JERBOA_AUTH_TOKEN",
    "JERBOA_OBSERVABILITY_TOKEN",
    "JERBOA_REGISTRY",
    "JERBOA_REGISTRY_TOKEN",
    "JERBOA_SIGNING_DIR",
    "JERBOA_PULL_MAX_BYTES",
    "JERBOA_RELEASE_BASE",
    "JERBOA_PACKAGE_ARCH",
}


class SkipBlocked(Exception):
    pass


class SkipNA(Exception):
    pass


@dataclass
class Row:
    idx: int
    block: str
    item: str
    case: str
    platform: str
    status: str  # PASA | FALLA | BLOQUEADO | NO APLICA
    cmd: str
    summary: str


class MockRegistryServer:
    """Servidor HTTP local que simula los endpoints de registry/pat/repo y release."""

    def __init__(self) -> None:
        self.requests: list[tuple[str, str, dict[str, str], str]] = []
        self.pats: list[dict] = []
        outer = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def _read_body(self) -> str:
                n = int(self.headers.get("Content-Length", "0") or "0")
                return self.rfile.read(n).decode("utf-8", errors="replace") if n else ""

            def _send_json(self, code: int, obj: object) -> None:
                data = json.dumps(obj).encode("utf-8")
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def _record(self, method: str) -> str:
                body = self._read_body()
                outer.requests.append((method, self.path, dict(self.headers), body))
                return body

            def do_GET(self):
                self._record("GET")
                if self.path.startswith("/auth/pats") or self.path.startswith("/api/v1/tokens"):
                    self._send_json(200, {"pats": outer.pats, "tokens": outer.pats})
                elif self.path.endswith("manifest.json"):
                    self._send_json(200, {"channel": "stable", "version": "v0.1.0"})
                else:
                    self._send_json(200, {"ok": True})

            def do_POST(self):
                body = self._record("POST")
                if self.path.startswith("/auth/pats") or self.path.startswith("/api/v1/tokens"):
                    req = json.loads(body) if body else {}
                    tok = {
                        "id": "tok-mock-1",
                        "name": req.get("name", "mock"),
                        "token": "jbt_mock_secret_value_123456",
                        "created_at": 1700000000,
                        "namespaces": req.get("namespaces", []),
                        "delete": bool(req.get("delete", False)),
                    }
                    outer.pats.append(tok)
                    self._send_json(201, tok)
                else:
                    self._send_json(200, {"ok": True})

            def do_PATCH(self):
                self._record("PATCH")
                self._send_json(200, {"ok": True, "updated": True})

            def do_PUT(self):
                self._record("PUT")
                self._send_json(200, {"ok": True})

            def do_DELETE(self):
                self._record("DELETE")
                outer.pats = [p for p in outer.pats if p["id"] not in self.path]
                self.send_response(204)
                self.end_headers()

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.port = self.server.server_address[1]
        self.host_port = f"127.0.0.1:{self.port}"
        self.url = f"http://{self.host_port}"
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    def close(self) -> None:
        self.server.shutdown()
        self.server.server_close()


def parse_spark_capabilities_snapshots(raw: str) -> bool:
    """Return False only when `spark --capabilities` reports ARM64 with GICv2.

    Real `spark --capabilities` JSON reports `"arch": "aarch64"` and
    `"gic": "v2"` on ARM64 GICv2 hosts (Raspberry Pi 4/5) where Spark
    intentionally refuses snapshots (see docs/snapshots.md). Any other
    architecture or GIC version requires full snapshot create/restore tests.
    """
    try:
        data = json.loads(raw)
    except (ValueError, TypeError):
        return True
    if not isinstance(data, dict):
        return True
    arch = str(data.get("arch", "")).lower()
    gic = str(data.get("gic", "")).lower()
    if arch in ("aarch64", "arm64") and gic == "v2":
        return False
    return True


class Harness:
    def __init__(
        self,
        bin_dir: Path,
        out_dir: Path,
        platform_label: str,
        install_sh: Path | None = None,
        images_repo: Path | None = None,
        prebuilt_probe: Path | None = None,
        prebuilt_mysql_api: Path | None = None,
    ) -> None:
        self.bin_dir = bin_dir.resolve()
        self.out_dir = out_dir.resolve()
        self.out_dir.mkdir(parents=True, exist_ok=True)
        self.platform_label = platform_label
        self.install_sh = install_sh.resolve() if install_sh else None
        self.images_repo = images_repo.resolve() if images_repo else None
        self.prebuilt_probe = prebuilt_probe.resolve() if prebuilt_probe else None
        self.prebuilt_mysql_api = prebuilt_mysql_api.resolve() if prebuilt_mysql_api else None
        self.is_win = os.name == "nt"
        self.is_mac = sys.platform == "darwin"
        self.is_linux = sys.platform.startswith("linux")
        self.arch = "arm64" if platform.machine().lower() in ("arm64", "aarch64") else "amd64"
        exe = ".exe" if self.is_win else ""
        self.jerboa = str(self.bin_dir / f"jerboa{exe}")
        self.jerboad = str(self.bin_dir / f"jerboad{exe}")
        self.burrow = str(self.bin_dir / f"burrow{exe}")
        self.spark = str(self.bin_dir / f"spark{exe}")
        self.jkernel = str(self.bin_dir / "jkernel")

        # Short isolated workspace:
        # - macOS: /private/tmp (respects the 104-byte Unix socket limit).
        # - Linux: prefer disk-backed TMPDIR (JERBOA_VERIFY_TMPDIR / RUNNER_TEMP /
        #   /var/tmp) so 2 GiB MySQL volumes never exhaust a small tmpfs /tmp.
        if self.is_mac:
            base_tmp = "/private/tmp"
        elif self.is_linux:
            base_tmp = tempfile.gettempdir()
            for cand in (os.environ.get("JERBOA_VERIFY_TMPDIR"), os.environ.get("RUNNER_TEMP"), "/var/tmp"):
                if cand and os.path.isdir(cand) and os.access(cand, os.W_OK):
                    base_tmp = cand
                    break
        else:
            base_tmp = os.environ.get("JERBOA_VERIFY_TMPDIR") or tempfile.gettempdir()
        self.work = Path(tempfile.mkdtemp(prefix="jbfull-", dir=base_tmp))
        self.home = self.work / "h"
        self.tmp = self.work / "t"
        self.sock_dir = self.tmp
        try:
            self.home.mkdir()
            self.tmp.mkdir()
            # Keep Unix domain sockets and --runtime-dir under a short /tmp path
            # so deep $RUNNER_TEMP paths (e.g. self-hosted ARM64 runners) never
            # exceed the 104/108-byte AF_UNIX sun_path limit, while disk-heavy
            # builds and 2 GiB volumes stay in self.work / self.tmp.
            if not self.is_win:
                self.sock_dir = Path(tempfile.mkdtemp(prefix="jbs-", dir="/private/tmp" if self.is_mac else "/tmp"))
            self.sock = str(self.sock_dir / "d.sock")
            self.host = f"unix://{self.sock}"

            # Preserve host Go/Rust/pnpm caches when running under isolated HOME
            self.env = dict(os.environ)
            if not self.is_win:
                real_home = Path.home()
                self.env.setdefault("GOPATH", str(real_home / "go"))
                if self.is_mac:
                    self.env.setdefault("GOCACHE", str(real_home / "Library/Caches/go-build"))
                    extra_paths = [
                        str(real_home / "Library/pnpm/bin"),
                        str(real_home / ".cargo/bin"),
                        "/opt/homebrew/opt/libpq/bin",
                        "/opt/homebrew/opt/mysql-client/bin",
                        "/opt/homebrew/bin",
                    ]
                else:
                    self.env.setdefault("GOCACHE", str(real_home / ".cache/go-build"))
                    extra_paths = [str(real_home / ".cargo/bin")]
                self.env.setdefault("GOMODCACHE", str(real_home / "go/pkg/mod"))
                self.env.setdefault("GOTOOLCHAIN", "auto")
                self.env.setdefault("RUSTUP_HOME", str(real_home / ".rustup"))
                self.env.setdefault("CARGO_HOME", str(real_home / ".cargo"))
                self.env["PATH"] = os.pathsep.join([str(self.bin_dir)] + extra_paths + [self.env.get("PATH", "")])
            else:
                self.env["PATH"] = f"{self.bin_dir}{os.pathsep}{self.env.get('PATH', '')}"

            self.env["HOME"] = str(self.home)
            if self.is_win:
                self.env["USERPROFILE"] = str(self.home)
            self.env["TMPDIR"] = str(self.tmp)
            self.env["JERBOA_HOST"] = self.host

            self.rows: list[Row] = []
            self.discovered_cmds: dict[str, set[str]] = {}
            self.discovered_daemon_flags: set[str] = set()
            self.covered_cmds: set[str] = set()
            self.covered_cmd_flags: set[tuple[str, str]] = set()
            self.covered_daemon_flags: set[str] = set()
            self.covered_toml: set[str] = set()
            self.covered_compose: set[str] = set()
            self.covered_env: set[str] = set()

            self.daemon_proc: subprocess.Popen | None = None
            self.daemon_log = self.work / "jerboad.log"
            self.log_fp = None
            self.mock_reg = MockRegistryServer()
            self._used_ports: set[int] = set()
            self.has_go = bool(shutil.which("go", path=self.env.get("PATH")))
            self.probe_image_ready = False
            self.snapshots_supported = self._probe_snapshots_supported()
        except BaseException:
            if self.sock_dir != self.tmp and self.sock_dir.exists():
                shutil.rmtree(self.sock_dir, ignore_errors=True)
            shutil.rmtree(self.work, ignore_errors=True)
            raise

    def _probe_snapshots_supported(self) -> bool:
        if not Path(self.spark).is_file():
            return True
        try:
            proc = subprocess.run(
                [self.spark, "--capabilities"],
                capture_output=True,
                text=True,
                timeout=10,
                check=False,
            )
        except (OSError, subprocess.TimeoutExpired):
            return True
        if proc.returncode != 0:
            return True
        return parse_spark_capabilities_snapshots(proc.stdout)

    def daemon_extra_args(self) -> list[str]:
        args = ["--burrow", self.burrow, "--spark-bin", self.spark]
        if Path(self.jkernel).exists():
            args += ["--jerboa-kernel", self.jkernel]
        return args

    def probe_toml_header(self) -> str:
        if self.has_go:
            return '[build]\nlang = "go"\n'
        return '[build]\nlang = "raw"\n[[copy]]\nsrc = "probe-bin"\ndst = "/program"\n[program]\npath = "/program"\n'

    def next_port(self) -> int:
        # Allocate a genuine free ephemeral port via the kernel so concurrent CI
        # jobs on a shared self-hosted runner never collide on fixed port ranges.
        for _ in range(64):
            with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
                s.bind(("127.0.0.1", 0))
                port = s.getsockname()[1]
            if port not in self._used_ports:
                self._used_ports.add(port)
                return port
        raise RuntimeError("unable to allocate a free ephemeral TCP port on 127.0.0.1")

    def mark_cmd(self, cmd_key: str, *flags: str) -> None:
        self.covered_cmds.add(cmd_key)
        for fl in flags:
            self.covered_cmd_flags.add((cmd_key, fl))

    def mark_daemon(self, *flags: str) -> None:
        self.covered_daemon_flags.update(flags)

    def mark_toml(self, *keys: str) -> None:
        self.covered_toml.update(keys)

    def mark_compose(self, *keys: str) -> None:
        self.covered_compose.update(keys)

    def mark_env(self, *vars_: str) -> None:
        self.covered_env.update(vars_)

    def add_row(self, block: str, item: str, case: str, status: str, cmd: str, summary: str) -> None:
        assert status in ("PASA", "FALLA", "BLOQUEADO", "NO APLICA")
        self.rows.append(
            Row(
                idx=len(self.rows) + 1,
                block=block,
                item=item,
                case=case,
                platform=self.platform_label,
                status=status,
                cmd=cmd,
                summary=summary.replace("\n", " ").strip()[:240],
            )
        )

    def check(
        self,
        block: str,
        item: str,
        case: str,
        cmd_desc: str,
        fn: Callable[[], str],
        cover: list[tuple[str, list[str]]] | None = None,
        daemon_flags: list[str] | None = None,
        toml_keys: list[str] | None = None,
        compose_keys: list[str] | None = None,
        env_vars: list[str] | None = None,
    ) -> bool:
        if cover:
            for c, fls in cover:
                self.mark_cmd(c, *fls)
        if daemon_flags:
            self.mark_daemon(*daemon_flags)
        if toml_keys:
            self.mark_toml(*toml_keys)
        if compose_keys:
            self.mark_compose(*compose_keys)
        if env_vars:
            self.mark_env(*env_vars)
        try:
            msg = fn()
            self.add_row(block, item, case, "PASA", cmd_desc, msg or "OK")
            return True
        except SkipBlocked as sb:
            self.add_row(block, item, case, "BLOQUEADO", cmd_desc, str(sb))
            return False
        except SkipNA as na:
            self.add_row(block, item, case, "NO APLICA", cmd_desc, str(na))
            return False
        except Exception as e:
            self.add_row(block, item, case, "FALLA", cmd_desc, f"{type(e).__name__}: {e}")
            return False

    def run(
        self,
        args: list[str],
        env: dict[str, str] | None = None,
        cwd: str | Path | None = None,
        timeout: int = 240,
        stdin_text: str | None = None,
    ) -> tuple[int, str, str]:
        try:
            p = subprocess.run(
                args,
                env=env if env is not None else self.env,
                cwd=str(cwd) if cwd else None,
                input=stdin_text,
                capture_output=True,
                text=True,
                timeout=timeout,
            )
            return p.returncode, p.stdout, p.stderr
        except FileNotFoundError as e:
            return 127, "", str(e)
        except subprocess.TimeoutExpired as e:
            out = e.stdout.decode() if isinstance(e.stdout, bytes) else (e.stdout or "")
            err = e.stderr.decode() if isinstance(e.stderr, bytes) else (e.stderr or "")
            return 124, out, f"TIMEOUT: {err}"

    def http_wait(self, url: str, timeout: float = 25.0, headers: dict[str, str] | None = None) -> tuple[int, str]:
        end = time.time() + timeout
        last = None
        while time.time() < end:
            try:
                req = urllib.request.Request(url, headers=headers or {})
                with urllib.request.urlopen(req, timeout=3) as r:
                    return r.status, r.read().decode("utf-8", errors="replace")
            except urllib.error.HTTPError as he:
                return he.code, he.read().decode("utf-8", errors="replace")
            except Exception as e:
                last = e
                time.sleep(0.25)
        raise RuntimeError(f"http_wait {url} failed: {last}")

    def udp_roundtrip(self, port: int, payload: bytes, timeout: float = 15.0) -> bytes:
        end = time.time() + timeout
        last = None
        while time.time() < end:
            try:
                with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
                    s.settimeout(1.5)
                    s.sendto(payload, ("127.0.0.1", port))
                    data, _ = s.recvfrom(1024)
                    return data
            except Exception as e:
                last = e
                time.sleep(0.25)
        raise RuntimeError(f"udp_roundtrip 127.0.0.1:{port} failed: {last}")

    # ------------------------------------------------------------------
    # Recursive --help discovery
    # ------------------------------------------------------------------
    def discover_help(self) -> None:
        queue: list[list[str]] = [[]]
        pkg_ops_hits: list[str] = []
        while queue:
            path = queue.pop(0)
            key = " ".join(["jerboa"] + path)
            if key in self.discovered_cmds:
                continue
            rc, out, err = self.run([self.jerboa] + path + ["--help"])
            txt = out + err
            if rc != 0:
                self.add_row("Inventario", f"{key} --help", "ayuda válida", "FALLA", f"{key} --help", f"rc={rc}")
            else:
                self.mark_cmd(key, "--help")
            local_part = txt.split("Global Flags:")[0]
            flags = set(re.findall(r"(?m)^\s+(?:-\w,\s+)?(--[a-zA-Z0-9][a-zA-Z0-9-]*)", local_part))
            self.discovered_cmds[key] = flags
            for line in txt.splitlines():
                if re.search(r"\b(pkg|pkgs|pkg-source|seed-pkg|ops)\b", line, re.I):
                    pkg_ops_hits.append(f"{key}: {line.strip()}")
            in_cmds = False
            for line in txt.splitlines():
                if re.match(r"^[A-Za-z ]*Commands:\s*$", line):
                    in_cmds = True
                    continue
                if in_cmds:
                    if not line.strip():
                        in_cmds = False
                        continue
                    m = re.match(r"^\s{2}([a-z0-9][a-z0-9-]*)\s+", line)
                    if m and m.group(1) != "help":
                        queue.append(path + [m.group(1)])

        rc_d, out_d, err_d = self.run([self.jerboad, "--help"])
        txt_d = out_d + err_d
        self.discovered_daemon_flags = set(
            re.findall(r"(?m)^\s+(?:-\w,\s+)?(--[a-zA-Z0-9][a-zA-Z0-9-]*)", txt_d)
        )
        self.mark_daemon("--help")
        for line in txt_d.splitlines():
            if re.search(r"\b(pkg|pkgs|pkg-source|seed-pkg|ops)\b", line, re.I):
                pkg_ops_hits.append(f"jerboad: {line.strip()}")

        total_pairs = sum(len(v) for v in self.discovered_cmds.values())
        if pkg_ops_hits or rc_d != 0:
            self.add_row("Inventario", "Crawler --help", "0 menciones pkg/ops", "FALLA", "--help recursivo", str(pkg_ops_hits[:3]))
        else:
            self.add_row(
                "Inventario",
                "Crawler --help jerboa + jerboad",
                f"{len(self.discovered_cmds)} comandos, {total_pairs} pares (cmd,flag), {len(self.discovered_daemon_flags)} flags jerboad",
                "PASA",
                "jerboa/jerboad --help recursivo",
                "0 menciones a pkg/ops",
            )

    # ------------------------------------------------------------------
    # Isolated main daemon lifecycle
    # ------------------------------------------------------------------
    def start_daemon(self, native_peering: str = "auto") -> None:
        if os.path.exists(self.sock):
            os.unlink(self.sock)
        self.log_fp = open(self.daemon_log, "a", encoding="utf-8")
        self.runtime_dir = self.sock_dir / "run"
        self.runtime_dir.mkdir(exist_ok=True)
        self.snap_dir = self.home / ".jerboa" / "custom-snaps"
        self.vmdisk_dir = self.home / ".jerboa" / "custom-vmdisks"
        self.store_dir = self.home / ".jerboa" / "images"
        self.signing_dir = self.home / ".jerboa"
        self.metrics_port = self.next_port()
        args = [
            self.jerboad,
            "--host", self.host,
            "--store", str(self.store_dir),
            "--signing-dir", str(self.signing_dir),
            "--runtime-dir", str(self.runtime_dir),
            "--snapshot-dir", str(self.snap_dir),
            "--snapshot-max-bytes", "34359738368",
            "--snapshot-max-count", "16",
            "--vm-disk-dir", str(self.vmdisk_dir),
            "--vm-log-max-bytes", "4194304",
            "--vm-store", "sqlite",
            "--log-format", "json",
            "--memory-reclaim=true",
            "--native-peering", native_peering,
            "--metrics-addr", f"127.0.0.1:{self.metrics_port}",
            "--burrow", self.burrow,
            "--spark-bin", self.spark,
        ]
        if Path(self.jkernel).exists():
            args += ["--jerboa-kernel", self.jkernel]
        self.daemon_proc = subprocess.Popen(args, env=self.env, stdout=self.log_fp, stderr=subprocess.STDOUT)
        for _ in range(60):
            if os.path.exists(self.sock) and self.run([self.jerboa, "status"])[0] == 0:
                break
            time.sleep(0.2)
        rc, o, e = self.run([self.jerboa, "status"])
        if rc != 0:
            raise RuntimeError(f"isolated jerboad failed to start: {o} {e}")
        self.mark_daemon(
            "--host", "--store", "--signing-dir", "--runtime-dir", "--snapshot-dir",
            "--snapshot-max-bytes", "--snapshot-max-count", "--vm-disk-dir",
            "--vm-log-max-bytes", "--vm-store", "--log-format", "--memory-reclaim",
            "--native-peering", "--metrics-addr", "--burrow", "--spark-bin", "--jerboa-kernel",
        )

    def stop_daemon(self) -> None:
        if self.daemon_proc and self.daemon_proc.poll() is None:
            self.daemon_proc.terminate()
            try:
                self.daemon_proc.wait(timeout=15)
            except Exception:
                self.daemon_proc.kill()
        if self.log_fp:
            self.log_fp.close()
            self.log_fp = None

    def build_probe_image(self) -> None:
        """Compila (o empaqueta desde --prebuilt-probe) `probe-go:latest` usada por las pruebas de red, volumen, 9p, DNS, UDP y señales."""
        if self.probe_image_ready:
            return
        self.probe_dir = self.work / "probe_go"
        self.probe_dir.mkdir(exist_ok=True)
        if not self.has_go:
            if not (self.prebuilt_probe and self.prebuilt_probe.exists()):
                return
            shutil.copy2(self.prebuilt_probe, self.probe_dir / "probe-bin")
            (self.probe_dir / "unikernel.toml").write_text(
                '[build]\nlang = "raw"\ndirs = ["/data", "/share"]\n'
                '[[copy]]\nsrc = "probe-bin"\ndst = "/program"\n'
                '[program]\npath = "/program"\n'
                '[run]\nmemory = "128M"\ncpus = 1\n',
                encoding="utf-8",
            )
            rc, o, e = self.run([self.jerboa, "build", str(self.probe_dir), "--name", "probe-go"])
            if rc != 0:
                raise RuntimeError(f"failed to build probe-go from prebuilt ELF: {o} {e}")
            self.probe_image_ready = True
            return
        (self.probe_dir / "go.mod").write_text("module probego\ngo 1.22\n", encoding="utf-8")
        (self.probe_dir / "main.go").write_text(
            '''package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

func main() {
	var sig atomic.Int64
	ch := make(chan os.Signal, 8)
	signal.Notify(ch, syscall.SIGUSR1)
	go func() {
		for range ch {
			sig.Add(1)
			fmt.Println("GOT_SIGUSR1")
		}
	}()

	// Optional UDP echo server on :9091
	go func() {
		pc, err := net.ListenPacket("udp", ":9091")
		if err != nil {
			return
		}
		buf := make([]byte, 1024)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				continue
			}
			pc.WriteTo([]byte("PONG:"+string(buf[:n])), addr)
		}
	}()

	if os.Getenv("SPAM_LOGS") == "1" {
		line := strings.Repeat("X", 200)
		for i := 0; i < 120; i++ {
			fmt.Printf("LOGLINE_%03d_%s\\n", i, line)
		}
	}

	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte("ok"))
	})
	http.HandleFunc("/share-write", func(w http.ResponseWriter, r *http.Request) {
		val := r.URL.Query().Get("v")
		if val == "" {
			val = "guest-wrote"
		}
		if err := os.WriteFile("/share/from-guest.txt", []byte(val), 0644); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Write([]byte("WRITTEN"))
	})
	http.HandleFunc("/vol-write", func(w http.ResponseWriter, r *http.Request) {
		val := r.URL.Query().Get("v")
		if val == "" {
			val = "vol-persisted"
		}
		f, err := os.OpenFile("/data/hello.txt", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if _, err := f.WriteString(val); err != nil {
			f.Close()
			http.Error(w, err.Error(), 500)
			return
		}
		if err := f.Sync(); err != nil {
			f.Close()
			http.Error(w, err.Error(), 500)
			return
		}
		f.Close()
		w.Write([]byte("VOL_WRITTEN"))
	})
	http.HandleFunc("/fetch", func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("url")
		c := &http.Client{Timeout: 3 * time.Second}
		resp, err := c.Get(target)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		w.WriteHeader(resp.StatusCode)
		w.Write(b)
	})
	http.HandleFunc("/dial", func(w http.ResponseWriter, r *http.Request) {
		addr := r.URL.Query().Get("addr")
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		conn.Close()
		w.Write([]byte("CONNECTED"))
	})
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		cwd, _ := os.Getwd()
		share, _ := os.ReadFile("/share/host.txt")
		vol, _ := os.ReadFile("/data/hello.txt")
		tpl, _ := os.ReadFile("/etc/app.conf")
		a, _ := os.ReadFile("/a.txt")
		b, _ := os.ReadFile("/b.txt")
		c, _ := os.ReadFile("/c.txt")
		sh, _ := os.ReadFile("/shared.txt")
		json.NewEncoder(w).Encode(map[string]any{
			"app":      "probe-ok",
			"id":       os.Getenv("NODE_ID"),
			"foo":      os.Getenv("FOO"),
			"bar":      os.Getenv("BAR"),
			"sigusr1":  sig.Load(),
			"share":    string(share),
			"vol":      string(vol),
			"tpl":      string(tpl),
			"args":     os.Args[1:],
			"cwd":      cwd,
			"uid":      os.Getuid(),
			"gid":      os.Getgid(),
			"k_a":      os.Getenv("K_A"),
			"k_b":      os.Getenv("K_B"),
			"k_c":      os.Getenv("K_C"),
			"k_shared": os.Getenv("K_SHARED"),
			"a":        string(a),
			"b":        string(b),
			"c":        string(c),
			"shared":   string(sh),
		})
	})
	fmt.Println("PROBE_READY")
	http.ListenAndServe(":8080", nil)
}
''',
            encoding="utf-8",
        )
        (self.probe_dir / "unikernel.toml").write_text(
            '[build]\nlang = "go"\ndirs = ["/data", "/share"]\n[run]\nmemory = "128M"\ncpus = 1\n',
            encoding="utf-8",
        )
        rc, o, e = self.run([self.jerboa, "build", str(self.probe_dir), "--name", "probe-go"])
        if rc != 0:
            raise RuntimeError(f"failed to build probe-go: {o} {e}")
        self.probe_image_ready = True

    # ------------------------------------------------------------------
    # Coverage Gates & report emission
    # ------------------------------------------------------------------
    def run_coverage_gates(self) -> tuple[bool, dict]:
        uncovered_cmds = sorted(set(self.discovered_cmds.keys()) - self.covered_cmds)
        all_pairs = {(c, f) for c, fls in self.discovered_cmds.items() for f in fls}
        uncovered_pairs = sorted(all_pairs - self.covered_cmd_flags)
        uncovered_daemon = sorted(self.discovered_daemon_flags - self.covered_daemon_flags)
        uncovered_toml = sorted(TOML_REQUIRED_KEYS - self.covered_toml)
        uncovered_compose = sorted(COMPOSE_REQUIRED_KEYS - self.covered_compose)
        uncovered_env = sorted(ENV_REQUIRED_VARS - self.covered_env)

        gates = {
            "cli_commands": {"covered": len(self.covered_cmds), "total": len(self.discovered_cmds), "missing": uncovered_cmds},
            "cli_cmd_flags": {"covered": len(self.covered_cmd_flags), "total": len(all_pairs), "missing": [list(x) for x in uncovered_pairs]},
            "jerboad_flags": {"covered": len(self.covered_daemon_flags), "total": len(self.discovered_daemon_flags), "missing": uncovered_daemon},
            "toml_keys": {"covered": len(self.covered_toml & TOML_REQUIRED_KEYS), "total": len(TOML_REQUIRED_KEYS), "missing": uncovered_toml},
            "compose_keys": {"covered": len(self.covered_compose & COMPOSE_REQUIRED_KEYS), "total": len(COMPOSE_REQUIRED_KEYS), "missing": uncovered_compose},
            "env_vars": {"covered": len(self.covered_env & ENV_REQUIRED_VARS), "total": len(ENV_REQUIRED_VARS), "missing": uncovered_env},
        }
        all_ok = not (uncovered_cmds or uncovered_pairs or uncovered_daemon or uncovered_toml or uncovered_compose or uncovered_env)

        for name, g in gates.items():
            st = "PASA" if not g["missing"] else "FALLA"
            self.add_row(
                "Coverage Gate 100%",
                f"Gate: {name}",
                f"{g['covered']}/{g['total']}",
                st,
                f"coverage_gate({name})",
                "100% cubierto" if st == "PASA" else f"faltan: {g['missing'][:8]}",
            )
        return all_ok, gates

    def counts(self) -> dict[str, int]:
        c = {"PASA": 0, "FALLA": 0, "BLOQUEADO": 0, "NO APLICA": 0}
        for r in self.rows:
            c[r.status] += 1
        return c

    def write_reports(self, gates: dict | None, profile: str = "full") -> None:
        c = self.counts()
        lines = [
            f"# Matriz exhaustiva de verificación ({profile}, {self.platform_label})",
            "",
            f"- **Totales exactos:** **{len(self.rows)}** filas — **PASA:** `{c['PASA']}` · **FALLA:** `{c['FALLA']}` · **BLOQUEADO:** `{c['BLOQUEADO']}` · **NO APLICA:** `{c['NO APLICA']}`",
        ]
        if gates is not None:
            lines.append(
                f"- **Coverage Gates:** CLI `{gates['cli_commands']['covered']}/{gates['cli_commands']['total']}` cmds, `{gates['cli_cmd_flags']['covered']}/{gates['cli_cmd_flags']['total']}` pares `(cmd,flag)` · `jerboad` `{gates['jerboad_flags']['covered']}/{gates['jerboad_flags']['total']}` · `unikernel.toml` `{gates['toml_keys']['covered']}/{gates['toml_keys']['total']}` · `compose.yaml` `{gates['compose_keys']['covered']}/{gates['compose_keys']['total']}` · `JERBOA_*` `{gates['env_vars']['covered']}/{gates['env_vars']['total']}`"
            )
        else:
            lines.append("- **Perfil:** `quick` (PR gate rápido y offline; los 6 Coverage Gates 100% corren en `--profile full`)")
        lines += [
            "",
            "| # | Bloque | Elemento | Caso | Plataforma | Estado | Comando | Salida |",
            "|---|---|---|---|---|---|---|---|",
        ]
        for r in self.rows:
            lines.append(f"| {r.idx} | {r.block} | `{r.item}` | {r.case} | {r.platform} | **{r.status}** | `{r.cmd}` | {r.summary} |")
        (self.out_dir / "MATRIX.md").write_text("\n".join(lines) + "\n", encoding="utf-8")
        (self.out_dir / "summary.json").write_text(
            json.dumps(
                {
                    "platform": self.platform_label,
                    "profile": profile,
                    "counts": c,
                    "total_rows": len(self.rows),
                    "gates": gates,
                },
                indent=2,
            )
            + "\n",
            encoding="utf-8",
        )

    def cleanup(self) -> None:
        self.stop_daemon()
        self.mock_reg.close()

        def _force_rm(func, path, _exc_info):
            try:
                os.chmod(path, 0o700)
                parent = os.path.dirname(path)
                if parent:
                    os.chmod(parent, 0o700)
                func(path)
            except OSError:
                pass

        shutil.rmtree(self.work, onerror=_force_rm)
        if self.sock_dir != self.tmp and self.sock_dir.exists():
            shutil.rmtree(self.sock_dir, onerror=_force_rm)
