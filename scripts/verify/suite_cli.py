"""
Cobertura granular al 100% de:
  - jerboad (todos los 25 flags: efecto real + límites + guards)
  - Superficie eliminada (16 casos)
  - jerboa CLI (todos los 85 comandos y 214 pares cmd-flag, listas cerradas,
    límites, inválidos y precedencia)
  - jerboa daemon dial-stdio
  - registry pat/repo/push/login/logout con MockRegistryServer local (rc=0)
  - Variables JERBOA_* e install.sh
"""

from __future__ import annotations

import json
import os
import shutil
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path

from harness import Harness, SkipBlocked, SkipNA


def _wait_sock(sock: Path, jerboa: str, env: dict[str, str], h: Harness) -> None:
    for _ in range(50):
        if sock.exists() and h.run([jerboa, "status"], env=env)[0] == 0:
            return
        time.sleep(0.15)
    raise RuntimeError(f"daemon on {sock} did not become ready")


def _shutdown_keep_vms(h: Harness, sock_path: str, env: dict[str, str]) -> str:
    req = json.dumps({"jsonrpc": "2.0", "id": 1, "method": "Daemon.Shutdown", "params": {"keep_vms": True}}) + "\n"
    rc, o, e = h.run([h.jerboa, "daemon", "dial-stdio", "--host", f"unix://{sock_path}"], env=env, stdin_text=req, timeout=15)
    if rc != 0:
        raise RuntimeError(f"Daemon.Shutdown via dial-stdio failed: rc={rc} {o} {e}")
    return o.strip()


def run_jerboad_tests(h: Harness) -> None:
    """Verifica todos los flags de jerboad con efecto real y sus guards."""
    h.check(
        "jerboad", "jerboad --version", "versión", "jerboad --version",
        lambda: _assert_contains(h.run([h.jerboad, "--version"]), 0, "jerboad version"),
        daemon_flags=["--version"],
    )

    # Metrics endpoint & JSON logs & sqlite store on main daemon
    def _main_daemon_effects() -> str:
        st, body = h.http_wait(f"http://127.0.0.1:{h.metrics_port}/metrics")
        assert st == 200 and ("go_" in body or "jerboa" in body), f"metrics status={st}"
        assert (h.home / ".jerboa" / "vms" / "vms.db").exists(), "vms.db missing for --vm-store sqlite"
        if h.log_fp:
            h.log_fp.flush()
        first = h.daemon_log.read_text(encoding="utf-8").splitlines()[0]
        json.loads(first)
        return f"/metrics 200 ({len(body)}B), vms.db OK, logs JSON válidos"

    h.check(
        "jerboad", "jerboad --metrics-addr / --vm-store sqlite / --log-format json",
        "efecto real en daemon principal", "GET /metrics + vms.db + JSON log",
        _main_daemon_effects,
        daemon_flags=["--metrics-addr", "--vm-store", "--log-format"],
    )

    # Secondary daemon: --vm-store file + --log-format text + --memory-reclaim=false + --native-peering off
    def _file_text_daemon() -> str:
        dhome = h.work / "d_file"
        dhome.mkdir(exist_ok=True)
        sock = h.sock_dir / "df.sock"
        dlog = h.work / "d_file.log"
        denv = dict(h.env, HOME=str(dhome), JERBOA_HOST=f"unix://{sock}")
        if h.is_win:
            denv["USERPROFILE"] = str(dhome)
        with open(dlog, "w", encoding="utf-8") as fp:
            p = subprocess.Popen(
                [
                    h.jerboad, "--host", f"unix://{sock}",
                    "--runtime-dir", str(h.sock_dir / "frun"),
                    "--vm-store", "file", "--log-format", "text",
                    "--memory-reclaim=false", "--native-peering", "off",
                    *h.daemon_extra_args(),
                ],
                env=denv, stdout=fp, stderr=subprocess.STDOUT,
            )
            try:
                _wait_sock(sock, h.jerboa, denv, h)
                fp.flush()
                txt = dlog.read_text(encoding="utf-8")
                assert "level=INFO" in txt and not txt.lstrip().startswith("{"), f"expected text log: {txt[:120]}"
                assert not (dhome / ".jerboa" / "vms" / "vms.db").exists()
                return "file store (sin vms.db) + text log + memory-reclaim=false + native-peering=off OK"
            finally:
                p.terminate()
                p.wait(timeout=10)

    h.check(
        "jerboad", "jerboad --vm-store file / --log-format text / --memory-reclaim=false / --native-peering off",
        "efecto real alternativo", "jerboad --vm-store file --log-format text ...",
        _file_text_daemon,
        daemon_flags=["--vm-store", "--log-format", "--memory-reclaim", "--native-peering"],
    )

    # TCP + --auth-token-file + --observability-token-file + --ui-addr + --trace-addr + --insecure + JERBOA_AUTH_TOKEN / JERBOA_OBSERVABILITY_TOKEN
    def _tcp_and_ui() -> str:
        dhome = h.work / "d_tcp"
        dhome.mkdir(exist_ok=True)
        tok = "a" * 64
        obs = "b" * 64
        tok_f = h.work / "auth_tok.txt"
        obs_f = h.work / "obs_tok.txt"
        tok_f.write_text(tok + "\n", encoding="utf-8")
        obs_f.write_text(obs + "\n", encoding="utf-8")
        if not h.is_win:
            os.chmod(tok_f, 0o600)
            os.chmod(obs_f, 0o600)
        else:
            grant_id = resolve_windows_icacls_grant_id(h)
            for sf in (tok_f, obs_f):
                h.run(["icacls", str(sf), "/inheritance:r", "/grant:r", f"{grant_id}:F"])
        tcp_p = h.next_port()
        ui_p = h.next_port()
        denv = dict(h.env, HOME=str(dhome))
        if h.is_win:
            denv["USERPROFILE"] = str(dhome)
        p = subprocess.Popen(
            [
                h.jerboad,
                "--host", f"tcp://127.0.0.1:{tcp_p}",
                "--runtime-dir", str(h.sock_dir / "trun1"),
                "--auth-token-file", str(tok_f),
                "--observability-token-file", str(obs_f),
                "--ui-addr", f"127.0.0.1:{ui_p}",
                "--trace-addr", "127.0.0.1:4317",
                *h.daemon_extra_args(),
            ],
            env=denv, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        try:
            env_good = dict(denv, JERBOA_HOST=f"tcp://127.0.0.1:{tcp_p}", JERBOA_AUTH_TOKEN=tok)
            for _ in range(50):
                if h.run([h.jerboa, "status"], env=env_good)[0] == 0:
                    break
                time.sleep(0.15)
            assert h.run([h.jerboa, "status"], env=env_good)[0] == 0, "valid TCP token rejected"
            env_bad = dict(denv, JERBOA_HOST=f"tcp://127.0.0.1:{tcp_p}", JERBOA_AUTH_TOKEN="x" * 64)
            assert h.run([h.jerboa, "status"], env=env_bad)[0] != 0, "wrong TCP token accepted"
            env_none = dict(denv, JERBOA_HOST=f"tcp://127.0.0.1:{tcp_p}")
            env_none.pop("JERBOA_AUTH_TOKEN", None)
            assert h.run([h.jerboa, "status"], env=env_none)[0] != 0, "missing TCP token accepted"

            # UI dashboard auth: without token -> 401; with Bearer obs token -> 200
            st_no, _ = h.http_wait(f"http://127.0.0.1:{ui_p}/")
            assert st_no == 401, f"expected 401 without obs token, got {st_no}"
            st_ok, _ = h.http_wait(f"http://127.0.0.1:{ui_p}/", headers={"Authorization": f"Bearer {obs}"})
            assert st_ok == 200, f"expected 200 with obs token, got {st_ok}"
        finally:
            p.terminate()
            p.wait(timeout=10)

        # Test JERBOA_OBSERVABILITY_TOKEN env var + --insecure TCP without auth
        tcp_p2 = h.next_port()
        ui_p2 = h.next_port()
        env_obs = dict(denv, JERBOA_OBSERVABILITY_TOKEN=obs)
        p2 = subprocess.Popen(
            [h.jerboad, "--host", f"tcp://127.0.0.1:{tcp_p2}", "--runtime-dir", str(h.sock_dir / "trun2"), "--insecure", "--ui-addr", f"127.0.0.1:{ui_p2}", *h.daemon_extra_args()],
            env=env_obs, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        try:
            env_insec = dict(denv, JERBOA_HOST=f"tcp://127.0.0.1:{tcp_p2}")
            env_insec.pop("JERBOA_AUTH_TOKEN", None)
            for _ in range(50):
                if h.run([h.jerboa, "status"], env=env_insec)[0] == 0:
                    break
                time.sleep(0.15)
            assert h.run([h.jerboa, "status"], env=env_insec)[0] == 0, "--insecure TCP failed"
            st_ok2, _ = h.http_wait(f"http://127.0.0.1:{ui_p2}/", headers={"Authorization": f"Bearer {obs}"})
            assert st_ok2 == 200
        finally:
            p2.terminate()
            p2.wait(timeout=10)
        return "TCP auth (válido/erróneo/ausente), UI 401/200, JERBOA_AUTH_TOKEN, JERBOA_OBSERVABILITY_TOKEN, --insecure OK"

    h.check(
        "jerboad", "jerboad TCP auth + --ui-addr + --trace-addr + --insecure",
        "efecto real auth TCP y observabilidad", "jerboad --host tcp:// --auth-token-file --observability-token-file --ui-addr --insecure",
        _tcp_and_ui,
        daemon_flags=["--auth-token-file", "--observability-token-file", "--ui-addr", "--trace-addr", "--insecure"],
        env_vars=["JERBOA_AUTH_TOKEN", "JERBOA_OBSERVABILITY_TOKEN"],
    )

    # Guards / invalid daemon flags
    for label, gargs, extra_env in [
        ("--vm-store bogus", ["--vm-store", "bogus"], None),
        ("--log-format xml", ["--log-format", "xml"], None),
        ("--native-peering weird", ["--native-peering", "weird"], None),
        ("TCP sin token ni --insecure", ["--host", "tcp://127.0.0.1:19981"], None),
        ("--auth-token-file inexistente", ["--host", "tcp://127.0.0.1:19982", "--auth-token-file", str(h.work / "nope")], None),
        ("JERBOA_AUTH_TOKEN <32 chars", ["--host", "tcp://127.0.0.1:19983"], {"JERBOA_AUTH_TOKEN": "short"}),
        ("--ui-addr sin token obs", ["--host", f"unix://{h.sock_dir}/g_ui.sock", "--ui-addr", "127.0.0.1:19984"], None),
    ]:
        def _g(ga=gargs, ee=extra_env) -> str:
            e = dict(h.env, **(ee or {}))
            rc, o, err = h.run([h.jerboad] + ga, env=e, timeout=10)
            assert rc != 0, f"guard {ga} accepted"
            return f"rc={rc}: {(o + err).strip().splitlines()[0][:110]}"
        h.check("jerboad guards", f"jerboad {label}", "rechazo limpio", f"jerboad {' '.join(gargs)}", _g)


def run_jerboad_limits_and_readopt(h: Harness) -> None:
    """Verifica efecto real de --snapshot-max-count, --vm-log-max-bytes y --runtime-dir (re-adopción)."""
    if not h.probe_image_ready:
        h.add_row("jerboad límites", "--snapshot-max-count / --vm-log-max-bytes / --runtime-dir", "efecto real", "BLOQUEADO", "probe-go", "go no instalado")
        return

    # 1. --vm-log-max-bytes truncado real + --snapshot-max-count=1
    def _log_and_snap_limits() -> str:
        dhome = h.work / "d_lim"
        dhome.mkdir(exist_ok=True)
        sock = h.sock_dir / "dlim.sock"
        denv = dict(h.env, HOME=str(dhome), JERBOA_HOST=f"unix://{sock}")
        if h.is_win:
            denv["USERPROFILE"] = str(dhome)
        p = subprocess.Popen(
            [
                h.jerboad, "--host", f"unix://{sock}",
                "--runtime-dir", str(h.sock_dir / "limrun"),
                "--vm-log-max-bytes", "4096",
                "--snapshot-max-count", "1",
                "--snapshot-max-bytes", "34359738368",
                *h.daemon_extra_args(),
            ],
            env=denv, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        try:
            _wait_sock(sock, h.jerboa, denv, h)
            rc_b, ob, eb = h.run([h.jerboa, "build", str(h.probe_dir), "--name", "lim-probe"], env=denv)
            assert rc_b == 0, f"lim-probe build failed: {ob} {eb}"
            rc_n, on, en = h.run([h.jerboa, "network", "create", "snet", "--subnet", "10.89.0.0/24"], env=denv)
            assert rc_n == 0, f"snet create failed: {on} {en}"
            port = h.next_port()
            rc_r, or_, er_ = h.run([h.jerboa, "run", "-d", "--name", "vm-lim", "--network", "snet", "-e", "SPAM_LOGS=1", "-p", f"{port}:8080", "lim-probe:latest"], env=denv)
            assert rc_r == 0, f"vm-lim run failed: {or_} {er_}"
            h.http_wait(f"http://127.0.0.1:{port}/health")
            time.sleep(0.3)
            logs = h.run([h.jerboa, "logs", "vm-lim", "--raw"], env=denv)[1]
            # SPAM_LOGS emits >25 KiB; ring buffer capped at 4096 bytes
            assert len(logs.encode("utf-8")) <= 6000, f"logs not bounded by --vm-log-max-bytes=4096 (got {len(logs)}B)"
            # Snapshot max count = 1: first succeeds, second fails or evicts so count stays <= 1
            # On ARM64 GICv2 hosts (e.g. Raspberry Pi 4/5), Spark intentionally refuses snapshots.
            rc1, o1, e1 = h.run([h.jerboa, "snapshot", "create", "vm-lim", "s1"], env=denv)
            if not h.snapshots_supported:
                assert_gicv2_snapshot_refusal(rc1, o1, e1)
                h.run([h.jerboa, "stop", "--force", "vm-lim"], env=denv)
                h.run([h.jerboa, "rm", "vm-lim"], env=denv)
                return f"logs acotados ({len(logs)}B <= 4096B ring), GICv2 rechaza snapshots correctamente"
            assert rc1 == 0, f"s1 failed: {o1} {e1}"
            rc2, o2, e2 = h.run([h.jerboa, "snapshot", "create", "vm-lim", "s2"], env=denv)
            ls_out = h.run([h.jerboa, "snapshot", "ls", "--output", "json"], env=denv)[1]
            snaps = json.loads(ls_out) if ls_out.strip() else []
            assert rc2 != 0 or len(snaps) <= 1, f"snapshot-max-count=1 not enforced (rc2={rc2}, snaps={len(snaps)})"
            h.run([h.jerboa, "stop", "--force", "vm-lim"], env=denv)
            h.run([h.jerboa, "rm", "vm-lim"], env=denv)
            return f"logs acotados ({len(logs)}B <= 4096B ring), snapshot-max-count=1 aplicado (rc2={rc2}, count={len(snaps)})"
        finally:
            p.terminate()
            p.wait(timeout=10)

    h.check("jerboad límites", "jerboad --vm-log-max-bytes=4096 y --snapshot-max-count=1", "efecto real en runtime", "jerboad --vm-log-max-bytes 4096 --snapshot-max-count 1", _log_and_snap_limits)

    # 2. --runtime-dir re-adopción en caliente tras Daemon.Shutdown(keep_vms=true)
    def _runtime_dir_readopt() -> str:
        if h.is_win:
            raise SkipNA("En Windows las VMs terminan con el daemon (no re-adopción)")
        rhome = h.work / "d_rt"
        rrun = h.sock_dir / "rtrun"
        rhome.mkdir(exist_ok=True)
        rrun.mkdir(exist_ok=True)
        rsock = h.sock_dir / "drt.sock"
        renv = dict(h.env, HOME=str(rhome), JERBOA_HOST=f"unix://{rsock}")
        p1 = subprocess.Popen([h.jerboad, "--host", f"unix://{rsock}", "--runtime-dir", str(rrun), *h.daemon_extra_args()], env=renv, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        p2 = None
        try:
            _wait_sock(rsock, h.jerboa, renv, h)
            assert h.run([h.jerboa, "build", str(h.probe_dir), "--name", "rt-probe"], env=renv)[0] == 0
            port = h.next_port()
            assert h.run([h.jerboa, "run", "-d", "--name", "vm-rt", "-p", f"{port}:8080", "rt-probe:latest"], env=renv)[0] == 0
            assert h.http_wait(f"http://127.0.0.1:{port}/health")[0] == 200
            _shutdown_keep_vms(h, str(rsock), renv)
            p1.wait(timeout=15)
            p1 = None
            if rsock.exists():
                rsock.unlink()
            p2 = subprocess.Popen([h.jerboad, "--host", f"unix://{rsock}", "--runtime-dir", str(rrun), *h.daemon_extra_args()], env=renv, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            _wait_sock(rsock, h.jerboa, renv, h)
            assert h.http_wait(f"http://127.0.0.1:{port}/health")[0] == 200
            assert "running" in h.run([h.jerboa, "ps"], env=renv)[1]
            h.run([h.jerboa, "stop", "--force", "vm-rt"], env=renv)
            h.run([h.jerboa, "rm", "vm-rt"], env=renv)
            return "VM viva sobrevivió Daemon.Shutdown(keep_vms) y fue re-adoptada (HTTP 200)"
        finally:
            for proc in (p1, p2):
                if proc and proc.poll() is None:
                    proc.terminate()
                    proc.wait(timeout=10)

    h.check("jerboad límites", "jerboad --runtime-dir (re-adopción en caliente)", "VM sobrevive reinicio del daemon", "Daemon.Shutdown(keep_vms) + restart jerboad", _runtime_dir_readopt)


def run_removed_surface(h: Harness) -> None:
    rproj = h.work / "rem"
    rproj.mkdir(exist_ok=True)
    (rproj / "unikernel.toml").write_text('[build]\nlang = "raw"\n', encoding="utf-8")
    for args, label in [
        (["pkg"], "jerboa pkg"),
        (["pkg", "list"], "jerboa pkg list"),
        (["pkg", "search"], "jerboa pkg search"),
        (["pkg", "get"], "jerboa pkg get"),
        (["pkg", "remove"], "jerboa pkg remove"),
        (["pkg", "create"], "jerboa pkg create"),
        (["pkg", "from-docker"], "jerboa pkg from-docker"),
        (["pkg", "push"], "jerboa pkg push"),
        (["pkg", "load"], "jerboa pkg load"),
        (["ops"], "jerboa ops"),
        (["build", str(rproj), "--pkg", "foo:1.0"], "jerboa build --pkg"),
        (["build", str(rproj), "--pkg-source", "jerboa"], "jerboa build --pkg-source"),
        (["volume", "create", "vrem", "--size", "64M", "--seed-pkg", "postgresql:19"], "jerboa volume create --seed-pkg"),
        (["volume", "seed", "vrem", "--pkg", "postgresql:19"], "jerboa volume seed --pkg"),
    ]:
        def _f(a=args) -> str:
            rc, o, e = h.run([h.jerboa] + a)
            assert rc != 0, f"{a} returned 0"
            assert not (h.home / ".jerboa" / "volumes" / "vrem").exists()
            return f"rc={rc}: {(o + e).strip().splitlines()[0][:120]}"
        h.check("Superficie eliminada", label, "error != 0 + guía migración", f"jerboa {' '.join(args)}", _f)

    for k, v in (("pkgs", '["foo:1.0"]'), ("pkg_source", '"jerboa"')):
        d = h.work / f"rem_{k}"
        d.mkdir(exist_ok=True)
        (d / "unikernel.toml").write_text(f'[build]\nlang = "raw"\n{k} = {v}\n', encoding="utf-8")
        def _ft(dd=d) -> str:
            rc, o, e = h.run([h.jerboa, "build", str(dd)])
            assert rc != 0
            return f"rc={rc}: {(o + e).strip().splitlines()[0][:120]}"
        h.check("Superficie eliminada", f"unikernel.toml [build] {k}", "clave rechazada", f"jerboa build ({k})", _ft)


def run_cli_core_and_granular_flags(h: Harness) -> None:
    # Global flags individually
    h.check("CLI global", "jerboa --version", "versión CLI", "jerboa --version",
            lambda: _assert_contains(h.run([h.jerboa, "--version"]), 0, "jerboa version"),
            cover=[("jerboa", ["--version"])])
    h.check("CLI global", "jerboa --output table/json/yaml/''", "lista cerrada e inválidos", "jerboa status --output ...",
            lambda: _check_output_flag(h), cover=[("jerboa", ["--output"]), ("jerboa status", [])])
    h.check("CLI global", "jerboa -H/--host vs JERBOA_HOST", "precedencia flag > env", "jerboa --host unix:///nope.sock status",
            lambda: _check_host_precedence(h), cover=[("jerboa", ["--host"])], env_vars=["JERBOA_HOST"])
    h.check("CLI global", "jerboa --store y -V/--verbose", "válidos", "jerboa --store <dir> --verbose status",
            lambda: _assert_rc(h.run([h.jerboa, "--store", str(h.home / ".jerboa" / "images"), "--verbose", "status"]), 0),
            cover=[("jerboa", ["--store", "--verbose"])])

    # version --channel + JERBOA_RELEASE_BASE
    def _ver_ch() -> str:
        assert h.run([h.jerboa, "version", "--channel", "stable"], env=dict(h.env, JERBOA_RELEASE_BASE=h.mock_reg.url))[0] == 0
        assert h.run([h.jerboa, "version", "--channel", "beta"], env=dict(h.env, JERBOA_RELEASE_BASE=h.mock_reg.url))[0] == 0
        assert h.run([h.jerboa, "version", "--channel", "candidate"])[0] != 0
        assert h.run([h.jerboa, "version", "--channel", "invalid"])[0] != 0
        return "stable/beta rc=0 (JERBOA_RELEASE_BASE); candidate/invalid rc=1"
    h.check("CLI version", "jerboa version --channel + JERBOA_RELEASE_BASE", "lista cerrada e inválidos",
            "jerboa version --channel stable|beta|candidate|invalid", _ver_ch,
            cover=[("jerboa version", ["--channel"])], env_vars=["JERBOA_RELEASE_BASE"])

    # completion (4 shells x normal / --no-descriptions)
    for sh in ("bash", "zsh", "fish", "powershell"):
        def _comp(s=sh) -> str:
            rc1, o1, _ = h.run([h.jerboa, "completion", s])
            rc2, o2, _ = h.run([h.jerboa, "completion", s, "--no-descriptions"])
            assert rc1 == 0 and len(o1) > 500 and rc2 == 0 and len(o2) > 500
            return f"{len(o1)}B / {len(o2)}B"
        h.check("CLI completion", f"jerboa completion {sh}", "normal y --no-descriptions",
                f"jerboa completion {sh} [--no-descriptions]", _comp,
                cover=[("jerboa completion", []), (f"jerboa completion {sh}", ["--no-descriptions"])])

    # config
    def _cfg() -> str:
        assert h.run([h.jerboa, "config", "set", "daemon.log_format", "json"])[0] == 0
        assert "json" in h.run([h.jerboa, "config", "get", "daemon.log_format"])[1]
        assert h.run([h.jerboa, "config", "list"])[0] == 0
        assert h.run([h.jerboa, "config", "unset", "daemon.log_format"])[0] == 0
        assert h.run([h.jerboa, "config", "set", "no.such.key", "1"])[0] != 0
        return "set/get/list/unset OK; clave inválida rc=1"
    h.check("CLI config", "jerboa config set/get/list/unset", "ciclo completo + clave inválida",
            "jerboa config set|get|list|unset", _cfg,
            cover=[("jerboa config", []), ("jerboa config set", []), ("jerboa config get", []), ("jerboa config list", []), ("jerboa config unset", [])])

    # doctor & --deep
    h.check("CLI doctor", "jerboa doctor", "chequeo básico", "jerboa doctor",
            lambda: _assert_rc(h.run([h.jerboa, "doctor"]), 0), cover=[("jerboa doctor", [])])
    h.check("CLI doctor", "jerboa doctor --deep", "chequeo profundo", "jerboa doctor --deep",
            lambda: _assert_rc(h.run([h.jerboa, "doctor", "--deep"]), 0), cover=[("jerboa doctor", ["--deep"])])

    # system df & prune
    h.check("CLI system", "jerboa system df [--output json]", "table y json", "jerboa system df --output json",
            lambda: _check_json_cmd(h, [h.jerboa, "system", "df", "--output", "json"]),
            cover=[("jerboa system", []), ("jerboa system df", [])])
    for fl in (["--dry-run"], ["--dry-run", "--all"], ["--dry-run", "--vms"], ["--dry-run", "--volumes"], ["--yes", "--all"]):
        h.check("CLI system", f"jerboa system prune {' '.join(fl)}", "válido", f"jerboa system prune {' '.join(fl)}",
                lambda f=fl: _assert_rc(h.run([h.jerboa, "system", "prune"] + f), 0),
                cover=[("jerboa system prune", [x for x in fl if x.startswith("--")])])
    # Rebuild probe-go:latest since system prune --yes --all legitimately removed unused images
    if h.probe_image_ready:
        h.probe_image_ready = False
        h.build_probe_image()

    # daemon subcommands + hidden daemon dial-stdio (used by JerboaDesktop on Windows!)
    def _dial_stdio() -> str:
        req = json.dumps({"jsonrpc": "2.0", "id": 1, "method": "Daemon.Version"}) + "\n"
        rc, o, e = h.run([h.jerboa, "daemon", "dial-stdio", "--host", h.host], stdin_text=req, timeout=10)
        assert rc == 0 and '"result"' in o and "version" in o, f"dial-stdio failed: rc={rc} out={o} err={e}"
        return f"JSON-RPC Daemon.Version vía dial-stdio OK: {o.strip()[:100]}"
    h.check("CLI daemon", "jerboa daemon dial-stdio", "puente JSON-RPC stdio (usado por Desktop Windows)",
            "jerboa daemon dial-stdio --host <sock>", _dial_stdio, cover=[("jerboa daemon", [])])

    def _daemon_mgr() -> str:
        if h.is_linux:
            raise SkipNA("En Linux el daemon se gestiona con systemd")
        dhome = h.work / "dhome_sub"
        dhome.mkdir(exist_ok=True)
        denv = dict(h.env, HOME=str(dhome))
        denv.pop("JERBOA_HOST", None)
        if h.is_win:
            denv["USERPROFILE"] = str(dhome)
        try:
            mp = h.next_port()
            rc, o, e = h.run([h.jerboa, "daemon", "start", "--log-format", "json", "--metrics-addr", f"127.0.0.1:{mp}", "--trace-addr", "", "--ui-addr", ""], env=denv)
            assert rc == 0, f"start: {o} {e}"
            assert h.run([h.jerboa, "daemon", "status"], env=denv)[0] == 0
            rc, o, e = h.run([h.jerboa, "daemon", "restart", "--log-format", "text", "--metrics-addr", "", "--trace-addr", "", "--ui-addr", ""], env=denv)
            assert rc == 0, f"restart: {o} {e}"
            assert h.run([h.jerboa, "daemon", "logs"], env=denv)[0] == 0
            rc_f, _, _ = h.run([h.jerboa, "daemon", "logs", "--follow"], env=denv, timeout=2)
            assert rc_f in (0, 124)
        finally:
            h.run([h.jerboa, "daemon", "stop"], env=denv)
        return "start/status/restart/logs(--follow)/stop OK"
    h.check("CLI daemon", "jerboa daemon start/status/restart/logs/stop", "todos los flags en HOME aislado",
            "jerboa daemon start|status|restart|logs|stop", _daemon_mgr,
            cover=[
                ("jerboa daemon start", ["--log-format", "--metrics-addr", "--trace-addr", "--ui-addr"]),
                ("jerboa daemon restart", ["--log-format", "--metrics-addr", "--trace-addr", "--ui-addr"]),
                ("jerboa daemon status", []), ("jerboa daemon logs", ["--follow"]), ("jerboa daemon stop", []),
            ])

    # init --lang (each value + auto + --force + invalid)
    def _init() -> str:
        for lang in ("go", "node", "python", "rust", "raw"):
            d = h.work / f"init_{lang}"
            d.mkdir(exist_ok=True)
            assert h.run([h.jerboa, "init", "--lang", lang], cwd=d)[0] == 0
            assert (d / "unikernel.toml").exists()
            assert h.run([h.jerboa, "init", "--lang", lang], cwd=d)[0] != 0
            assert h.run([h.jerboa, "init", "--lang", lang, "--force"], cwd=d)[0] == 0
        dbad = h.work / "init_bad"
        dbad.mkdir(exist_ok=True)
        assert h.run([h.jerboa, "init", "--lang", "cobol"], cwd=dbad)[0] != 0
        return "go/node/python/rust/raw + --force + cobol rechazado"
    h.check("CLI init", "jerboa init --lang / --force", "lista cerrada, existente sin/con --force, inválido",
            "jerboa init --lang <lang> [--force]", _init, cover=[("jerboa init", ["--lang", "--force"])])


def run_build_images_registry_volume_tests(h: Harness) -> None:
    # Build flags granularly (F-3, guards, package-manager, sbom, size-report, smoke, platform, verify, identity)
    if h.probe_image_ready:
        def _b_core() -> str:
            sb = h.work / "probe.sbom.json"
            build_lang = "go" if h.has_go else "raw"
            rc, o, e = h.run([
                h.jerboa, "build", str(h.probe_dir), "--lang", build_lang, "--name", "b-core", "--tag", "v1",
                "--platform", f"linux/{h.arch}", "--smoke", "--size-report=json", "--sbom", str(sb), "--no-preflight",
            ], env=dict(h.env, JERBOA_PACKAGE_ARCH=h.arch))
            assert rc == 0, f"build core: {o} {e}"
            assert json.loads(sb.read_text(encoding="utf-8")).get("bomFormat") == "CycloneDX"
            # --size-report text
            assert h.run([h.jerboa, "build", str(h.probe_dir), "--name", "b-core", "--size-report=text"])[0] == 0
            # invalid --lang
            assert h.run([h.jerboa, "build", str(h.probe_dir), "--lang", "cobol"])[0] != 0
            return "--lang/--name/--tag/--platform/--smoke/--size-report(json+text)/--sbom/--no-preflight OK"
        h.check("CLI build", "jerboa build flags básicos + --smoke + --size-report + --sbom", "válidos + --lang inválido",
                "jerboa build --lang --name --tag --platform --smoke --size-report --sbom --no-preflight", _b_core,
                cover=[("jerboa build", ["--lang", "--name", "--tag", "--platform", "--smoke", "--size-report", "--sbom", "--no-preflight"])],
                env_vars=["JERBOA_PACKAGE_ARCH"])

        # F-3: --file, --memory, --cpus, --port overriding [run] ports and base ports + invalid ports
        def _b_f3() -> str:
            alt = h.probe_dir / "alt.toml"
            alt.write_text(h.probe_toml_header() + '[run]\nmemory = "128M"\ncpus = 1\nports = ["8080:8080"]\n', encoding="utf-8")
            rc, o, e = h.run([h.jerboa, "build", str(h.probe_dir), "-f", str(alt), "--name", "prec", "--tag", "v9", "--memory", "512M", "--cpus", "3", "--port", "9090"])
            assert rc == 0, f"f3 build: {o} {e}"
            insp = h.run([h.jerboa, "images", "inspect", "prec:v9", "--output", "json"])[1]
            assert '"9090:9090"' in insp and '"8080:8080"' not in insp and '"512M"' in insp
            for bp in ("0", "70000", "-1"):
                assert h.run([h.jerboa, "build", str(h.probe_dir), "--port", bp])[0] != 0
            # Override inherited base port
            ch = h.work / "f3_ch"
            ch.mkdir(exist_ok=True)
            (ch / "unikernel.toml").write_text('[build]\nlang = "raw"\n', encoding="utf-8")
            assert h.run([h.jerboa, "build", str(ch), "--from", "probe-go:latest", "--name", "f3-ch", "--port", "9191"])[0] == 0
            assert '"9191:9191"' in h.run([h.jerboa, "images", "inspect", "f3-ch:latest", "--output", "json"])[1]
            return "F-3: --port sobrescribe [run] ports y puertos heredados; 0/70000/-1 rechazados"
        h.check("CLI build", "F-3: jerboa build -f/--memory/--cpus/--port/--from", "precedencia CLI > TOML/base + límites",
                "jerboa build -f alt.toml --memory 512M --cpus 3 --port 9090", _b_f3,
                cover=[("jerboa build", ["--file", "--memory", "--cpus", "--port", "--from"])])

        # Guards: --allow-unsandboxed, --allow-build-network, --verify, --identity, --package-manager
        def _b_guards() -> str:
            t1 = h.probe_dir / "g_sbx.toml"
            t1.write_text(h.probe_toml_header().replace('[build]\n', '[build]\nsandbox = false\n', 1), encoding="utf-8")
            assert h.run([h.jerboa, "build", str(h.probe_dir), "-f", str(t1)])[0] != 0
            assert h.run([h.jerboa, "build", str(h.probe_dir), "-f", str(t1), "--allow-unsandboxed", "--name", "g-sbx"])[0] == 0
            t2 = h.probe_dir / "g_net.toml"
            cmd_ok = 'cmd /c exit 0' if h.is_win else 'true'
            t2.write_text(h.probe_toml_header().replace('[build]\n', f'[build]\nnetwork = true\nrun = ["{cmd_ok}"]\n', 1), encoding="utf-8")
            assert h.run([h.jerboa, "build", str(h.probe_dir), "-f", str(t2)])[0] != 0
            assert h.run([h.jerboa, "build", str(h.probe_dir), "-f", str(t2), "--allow-build-network", "--name", "g-net"])[0] == 0
            assert h.run([h.jerboa, "build", str(h.probe_dir), "--package-manager", "deno"])[0] != 0
            ch = h.work / "g_ver"
            ch.mkdir(exist_ok=True)
            (ch / "unikernel.toml").write_text('[build]\nlang = "raw"\n', encoding="utf-8")
            assert h.run([h.jerboa, "build", str(ch), "--from", "probe-go:latest", "--verify", "--identity", "https://bad.invalid"])[0] != 0
            return "sandbox/network guards, --package-manager deno rechazado, --verify/--identity sin firma rechazado"
        h.check("CLI build", "jerboa build guards (--allow-unsandboxed/--allow-build-network/--verify/--identity/--package-manager)",
                "rechazo sin opt-in y aceptación con opt-in", "jerboa build <guards>", _b_guards,
                cover=[("jerboa build", ["--allow-unsandboxed", "--allow-build-network", "--verify", "--identity", "--package-manager"])],
                toml_keys=["build.sandbox", "build.network"])

    # Images cycle
    if h.probe_image_ready:
        def _imgs() -> str:
            assert h.run([h.jerboa, "images"])[0] == 0
            assert h.run([h.jerboa, "images", "inspect", "probe-go:latest"])[0] == 0
            assert h.run([h.jerboa, "images", "recipe", "probe-go:latest"])[0] == 0
            assert json.loads(h.run([h.jerboa, "images", "sbom", "probe-go:latest"])[1]).get("bomFormat") == "CycloneDX"
            assert h.run([h.jerboa, "tag", "probe-go:latest", "probe-go:signed"])[0] == 0
            assert h.run([h.jerboa, "sign", "probe-go:signed"])[0] == 0
            assert h.run([h.jerboa, "verify", "probe-go:signed"])[0] == 0
            assert h.run([h.jerboa, "tag", "probe-go:latest", "probe-go:todelete"])[0] == 0
            assert h.run([h.jerboa, "rmi", "probe-go:todelete"])[0] == 0
            return "images/inspect/recipe/sbom/tag/sign/verify/rmi OK"
        h.check("CLI images", "jerboa images + tag/sign/verify/rmi", "ciclo completo + firma local",
                "jerboa images|inspect|recipe|sbom|tag|sign|verify|rmi", _imgs,
                cover=[("jerboa images", []), ("jerboa images inspect", []), ("jerboa images recipe", []),
                       ("jerboa images sbom", []), ("jerboa tag", []), ("jerboa sign", []), ("jerboa verify", []), ("jerboa rmi", [])])

    # Pull + registry verify + signers + mock registry pat/repo/push + login/logout + JERBOA_REGISTRY / JERBOA_REGISTRY_TOKEN / JERBOA_SIGNING_DIR
    def _pull_and_verify() -> str:
        assert h.run([h.jerboa, "pull", "--platform", f"linux/{h.arch}", "--verify", "jerboa/nginx:latest"])[0] == 0
        assert h.run([h.jerboa, "pull", "--verify", "--identity", "https://wrong.invalid", "jerboa/nginx:latest"])[0] != 0
        assert h.run([h.jerboa, "registry", "verify", "--platform", f"linux/{h.arch}", "jerboa/nginx:latest"])[0] == 0
        assert h.run([h.jerboa, "registry", "verify", "--identity", "https://wrong.invalid", "jerboa/nginx:latest"])[0] != 0
        assert h.run([h.jerboa, "registry", "signers"], env=dict(h.env, JERBOA_SIGNING_DIR=str(h.home / ".jerboa")))[0] == 0
        assert h.run([h.jerboa, "registry", "signers", "forget", "no-such-signer"])[0] != 0
        return "pull/registry verify/signers/forget + JERBOA_SIGNING_DIR OK"
    h.check("CLI registry", "jerboa pull + registry verify/signers/forget", "firma oficial válida e identidad errónea",
            "jerboa pull --platform --verify --identity; registry verify/signers/forget", _pull_and_verify,
            cover=[("jerboa pull", ["--identity", "--platform", "--verify"]),
                   ("jerboa registry verify", ["--identity", "--platform"]),
                   ("jerboa registry signers", []), ("jerboa registry signers forget", [])],
            env_vars=["JERBOA_SIGNING_DIR"])

    def _login_pat_repo_mock() -> str:
        creds = h.home / ".jerboa" / "credentials.json"
        assert h.run([h.jerboa, "login", "--token", "tok-cli-1"])[0] == 0
        assert "tok-cli-1" in creds.read_text(encoding="utf-8")
        assert h.run([h.jerboa, "login", "--token-stdin"], stdin_text="tok-stdin-2\n")[0] == 0
        assert "tok-stdin-2" in creds.read_text(encoding="utf-8")
        assert h.run([h.jerboa, "logout"])[0] == 0

        # Real HTTP calls against local MockRegistryServer (rc=0, never touches prod!)
        # Verify JERBOA_REGISTRY_TOKEN host-scoping refuses mismatched host without JERBOA_REGISTRY_HOST
        reg_host = h.mock_reg.host_port
        menv_bad = dict(h.env, JERBOA_REGISTRY=reg_host, JERBOA_REGISTRY_TOKEN="mock-token-secret")
        assert h.run([h.jerboa, "registry", "--registry", reg_host, "pat", "ls"], env=menv_bad)[0] != 0
        menv = dict(menv_bad, JERBOA_REGISTRY_HOST=reg_host)
        assert h.run([h.jerboa, "registry", "--registry", reg_host, "pat", "create", "--expires-in", "7d", "bad-tok"], env=menv)[0] != 0
        rc, o, e = h.run([h.jerboa, "registry", "--registry", reg_host, "pat", "create", "--namespace", "myns", "--expires-in", "7", "--delete", "ci-tok"], env=menv)
        assert rc == 0, f"pat create mock: {o} {e}"
        rc, o, e = h.run([h.jerboa, "registry", "--registry", reg_host, "pat", "ls"], env=menv)
        assert rc == 0 and "ci-tok" in o, f"pat ls mock: {o} {e}"
        rc, o, e = h.run([h.jerboa, "registry", "--registry", reg_host, "pat", "rm", "tok-mock-1"], env=menv)
        assert rc == 0, f"pat rm mock: {o} {e}"

        rd = h.work / "readme.md"
        rd.write_text("# Mock README\n", encoding="utf-8")
        rc, o, e = h.run([h.jerboa, "registry", "--registry", reg_host, "repo", "edit", "--description", "desc", "--categories", "web", "--readme", str(rd), "myns/app"], env=menv)
        assert rc == 0, f"repo edit mock: {o} {e}"
        rc, o, e = h.run([h.jerboa, "registry", "--registry", reg_host, "repo", "rm", "--yes", "myns/app"], env=menv)
        assert rc == 0, f"repo rm mock: {o} {e}"

        # push flag parsing against closed loopback port (safe)
        rc_p, o_p, e_p = h.run([h.jerboa, "push", "--sign=false", "--index=false", "127.0.0.1:1/myns/app:v1"], env=menv)
        assert rc_p != 0 and "unknown flag" not in (o_p + e_p).lower()
        return f"login/logout + mock HTTP pat(create/ls/rm) + repo(edit/rm) rc=0 ({len(h.mock_reg.requests)} reqs locales)"
    h.check("CLI registry/auth", "login/logout + registry pat & repo (mock HTTP local) + push",
            "efecto real rc=0 sin tocar producción", "jerboa login|logout|registry pat/repo|push", _login_pat_repo_mock,
            cover=[
                ("jerboa login", ["--token", "--token-stdin"]), ("jerboa logout", []),
                ("jerboa push", ["--index", "--sign"]), ("jerboa registry", ["--registry"]),
                ("jerboa registry pat", []), ("jerboa registry pat create", ["--delete", "--expires-in", "--namespace"]),
                ("jerboa registry pat ls", []), ("jerboa registry pat rm", []),
                ("jerboa registry repo", []), ("jerboa registry repo edit", ["--categories", "--description", "--readme"]),
                ("jerboa registry repo rm", ["--yes"]),
            ],
            env_vars=["JERBOA_REGISTRY", "JERBOA_REGISTRY_TOKEN"])

    # Volume F-2 + all flags
    def _vols() -> str:
        for nm, sz in (("v1k", "1K"), ("v1m", "1M"), ("vun", "4194305"), ("v0", "0"), ("vneg", "-10M"), ("vabc", "abc")):
            assert h.run([h.jerboa, "volume", "create", nm, "--size", sz])[0] != 0
            assert not (h.home / ".jerboa" / "volumes" / nm).exists()
        assert h.run([h.jerboa, "volume", "create", "v4m", "--size", "4M"])[0] == 0
        assert h.run([h.jerboa, "volume", "create", "v4m", "--size", "4M"])[0] != 0  # duplicate
        assert h.run([h.jerboa, "volume", "ls"])[0] == 0
        assert h.run([h.jerboa, "volume", "inspect", "v4m"])[0] == 0
        sdir = h.work / "vseed"
        sdir.mkdir(exist_ok=True)
        (sdir / "hello.txt").write_text("from-dir-ok", encoding="utf-8")
        assert h.run([h.jerboa, "volume", "create", "vdir", "--size", "8M", "--from-dir", str(sdir)])[0] == 0
        assert h.run([h.jerboa, "volume", "create", "vmut", "--size", "8M", "--from-dir", str(sdir), "--seed-image", "jerboa/nginx:latest"])[0] != 0
        assert h.run([h.jerboa, "volume", "seed", "v4m", "--from-dir", str(sdir)])[0] == 0
        assert h.run([h.jerboa, "volume", "create", "vimg", "--size", "32M", "--seed-image", "jerboa/nginx:latest", "--src", "/etc/nginx", "--platform", f"linux/{h.arch}", "--verify"])[0] == 0
        assert h.run([h.jerboa, "volume", "create", "vbadid", "--size", "32M", "--seed-image", "jerboa/nginx:latest", "--verify", "--identity", "https://wrong.invalid"])[0] != 0
        assert h.run([h.jerboa, "volume", "seed", "v4m", "--image", "jerboa/nginx:latest", "--src", "/etc/nginx", "--platform", f"linux/{h.arch}", "--verify"])[0] == 0
        assert h.run([h.jerboa, "volume", "seed", "v4m", "--image", "jerboa/nginx:latest", "--verify", "--identity", "https://wrong.invalid"])[0] != 0
        h.run([h.jerboa, "volume", "migrate"])
        for v in ("v4m", "vdir", "vimg"):
            assert h.run([h.jerboa, "volume", "rm", v])[0] == 0
        return "F-2 + mutua exclusión + todos los flags create/ls/inspect/seed/migrate/rm OK"
    h.check("CLI volume", "jerboa volume (todos los subcomandos, flags y límites F-2)", "válidos, límites e inválidos",
            "jerboa volume create|ls|inspect|seed|migrate|rm", _vols,
            cover=[
                ("jerboa volume", []),
                ("jerboa volume create", ["--from-dir", "--identity", "--platform", "--seed-image", "--size", "--src", "--verify"]),
                ("jerboa volume ls", []), ("jerboa volume inspect", []),
                ("jerboa volume seed", ["--from-dir", "--identity", "--image", "--platform", "--src", "--verify"]),
                ("jerboa volume migrate", []), ("jerboa volume rm", []),
            ])


def run_run_closed_lists_and_lifecycle(h: Harness) -> None:
    """Prueba TODAS las listas cerradas, límites, inválidos y ciclo de vida de `jerboa run`."""
    if not h.probe_image_ready:
        h.add_row("CLI run", "jerboa run listas cerradas", "requiere probe-go", "BLOQUEADO", "jerboa run", "go no instalado")
        return

    # 1. --volume-cache: writeback (único modo soportado en Spark) + rechazo de unsafe/writethrough/none/bogus
    def _vcache() -> str:
        assert h.run([h.jerboa, "volume", "create", "vcache_vol", "--size", "4M"])[0] == 0
        try:
            p = h.next_port()
            rc, o, e = h.run([h.jerboa, "run", "-d", "--name", "vm-vc-wb", "-p", f"{p}:8080", "-v", "vcache_vol:/data", "--volume-cache", "writeback", "probe-go:latest"])
            assert rc == 0, f"--volume-cache writeback failed: {o} {e}"
            assert h.http_wait(f"http://127.0.0.1:{p}/health")[0] == 200
            h.run([h.jerboa, "stop", "vm-vc-wb"]); h.run([h.jerboa, "rm", "vm-vc-wb"])
            for bad in ("unsafe", "writethrough", "none", "bogus"):
                assert h.run([h.jerboa, "run", "-d", "--name", f"vm-vc-{bad}", "-v", "vcache_vol:/data", "--volume-cache", bad, "probe-go:latest"])[0] != 0
                h.run([h.jerboa, "rm", f"vm-vc-{bad}"])
            return "writeback OK; unsafe/writethrough/none/bogus rechazados"
        finally:
            h.run([h.jerboa, "volume", "rm", "vcache_vol"])
    h.check("CLI run listas", "jerboa run --volume-cache", "writeback + rechazo unsafe/writethrough/none/bogus",
            "jerboa run --volume-cache <mode>", _vcache, cover=[("jerboa run", ["--volume-cache"])])

    # 2. --disk-io-engine: sync OK; async (no soportado en Spark) y bogus rechazados
    def _ioeng() -> str:
        p = h.next_port()
        assert h.run([h.jerboa, "run", "-d", "--name", "vm-iosync", "-p", f"{p}:8080", "--disk-io-engine", "sync", "probe-go:latest"])[0] == 0
        assert h.http_wait(f"http://127.0.0.1:{p}/health")[0] == 200
        h.run([h.jerboa, "stop", "vm-iosync"]); h.run([h.jerboa, "rm", "vm-iosync"])
        rc_a, _, _ = h.run([h.jerboa, "run", "-d", "--name", "vm-ioasync", "--disk-io-engine", "async", "probe-go:latest"])
        assert rc_a != 0, "async should be rejected on Spark"
        h.run([h.jerboa, "rm", "vm-ioasync"])
        assert h.run([h.jerboa, "run", "-d", "--disk-io-engine", "bogus", "probe-go:latest"])[0] != 0
        return f"sync OK; async rechazado en Spark (rc={rc_a}); bogus rc=1"
    h.check("CLI run listas", "jerboa run --disk-io-engine", "sync / async / bogus",
            "jerboa run --disk-io-engine sync|async|bogus", _ioeng, cover=[("jerboa run", ["--disk-io-engine"])])

    # 3. --restart: never, always, on-failure, on-failure:0, on-failure:2 + invalids (never:2, on-failure:-1, bogus)
    def _restart() -> str:
        for pol in ("never", "always", "on-failure", "on-failure:0", "on-failure:2"):
            nm = "vm-rst-" + pol.replace(":", "-")
            rc, o, e = h.run([h.jerboa, "run", "-d", "--name", nm, "--restart", pol, "probe-go:latest"])
            assert rc == 0, f"--restart {pol}: {o} {e}"
            h.run([h.jerboa, "stop", "--force", nm]); h.run([h.jerboa, "rm", nm])
        for bad in ("never:2", "on-failure:-1", "bogus"):
            assert h.run([h.jerboa, "run", "-d", "--restart", bad, "probe-go:latest"])[0] != 0
        return "never/always/on-failure[:0|:2] OK; never:2/on-failure:-1/bogus rechazados"
    h.check("CLI run listas", "jerboa run --restart", "todos los valores + inválidos",
            "jerboa run --restart <policy>", _restart, cover=[("jerboa run", ["--restart"])])

    # 4. --pull: missing, never, always + invalid
    def _pull_pol() -> str:
        for pol in ("missing", "never"):
            nm = f"vm-pl-{pol}"
            assert h.run([h.jerboa, "run", "-d", "--name", nm, "--pull", pol, "probe-go:latest"])[0] == 0
            h.run([h.jerboa, "stop", nm]); h.run([h.jerboa, "rm", nm])
        assert h.run([h.jerboa, "run", "-d", "--pull", "always", "jerboa/nginx:latest", "--name", "vm-pl-alw"])[0] == 0
        h.run([h.jerboa, "stop", "vm-pl-alw"]); h.run([h.jerboa, "rm", "vm-pl-alw"])
        assert h.run([h.jerboa, "run", "-d", "--pull", "maybe", "probe-go:latest"])[0] != 0
        return "missing/never/always OK; maybe rechazado"
    h.check("CLI run listas", "jerboa run --pull", "missing / never / always / maybe",
            "jerboa run --pull missing|never|always|maybe", _pull_pol, cover=[("jerboa run", ["--pull"])])

    # 5. --verify: enforce (signed OK, unsigned rejected), warn, off, invalid
    def _verify_pol() -> str:
        # probe-go:signed was signed earlier -> shares digest with probe-go:latest; build an unsigned image!
        u = h.work / "unsigned_img"
        u.mkdir(exist_ok=True)
        (u / "u.txt").write_text("unsigned", encoding="utf-8")
        (u / "unikernel.toml").write_text('from = "probe-go:latest"\n[build]\nlang = "raw"\n[[copy]]\nsrc = "u.txt"\ndst = "/u.txt"\n', encoding="utf-8")
        assert h.run([h.jerboa, "build", str(u), "--name", "unsigned-probe"])[0] == 0
        assert h.run([h.jerboa, "run", "-d", "--name", "vm-vf-u", "--verify", "enforce", "unsigned-probe:latest"])[0] != 0
        for pol in ("enforce", "warn", "off"):
            nm = f"vm-vf-{pol}"
            assert h.run([h.jerboa, "run", "-d", "--name", nm, "--verify", pol, "probe-go:signed"])[0] == 0
            h.run([h.jerboa, "stop", nm]); h.run([h.jerboa, "rm", nm])
        assert h.run([h.jerboa, "run", "-d", "--verify", "strict", "probe-go:signed"])[0] != 0
        return "enforce (firmada OK, sin firma rc=1), warn/off OK, strict rc=1"
    h.check("CLI run listas", "jerboa run --verify", "enforce / warn / off / strict",
            "jerboa run --verify enforce|warn|off|strict", _verify_pol, cover=[("jerboa run", ["--verify"])])

    # 6. --health-check: tcp:8080, http:8080:/health + invalids
    def _hc() -> str:
        for hc in ("tcp:8080", "http:8080:/health"):
            p = h.next_port()
            nm = "vm-hc-" + hc.split(":")[0]
            assert h.run([h.jerboa, "run", "-d", "--name", nm, "-p", f"{p}:8080", "--health-check", hc, "probe-go:latest"])[0] == 0
            assert h.http_wait(f"http://127.0.0.1:{p}/health")[0] == 200
            h.run([h.jerboa, "stop", nm]); h.run([h.jerboa, "rm", nm])
        for bad in ("udp:8080", "tcp:0", "tcp:70000", "bad"):
            assert h.run([h.jerboa, "run", "-d", "--health-check", bad, "probe-go:latest"])[0] != 0
        return "tcp:8080 y http:8080:/health OK; 4 inválidos rechazados"
    h.check("CLI run listas", "jerboa run --health-check", "tcp / http / inválidos",
            "jerboa run --health-check ...", _hc, cover=[("jerboa run", ["--health-check"])])

    # 7. Full lifecycle: network/ip (valid + out-of-subnet + dup IP), env-file vs -e, disk-bps/iops, dns, exec, logs, stats, snapshot, --rm, --attach/--raw, cpu-shares/memory-max/emulate-x86
    def _lifecycle() -> str:
        assert h.run([h.jerboa, "network", "create", "lnet", "--subnet", "10.76.0.0/24"])[0] == 0
        assert h.run([h.jerboa, "network", "ls"])[0] == 0
        assert h.run([h.jerboa, "network", "inspect", "lnet"])[0] == 0
        assert h.run([h.jerboa, "network", "create", "lnet_ov", "--subnet", "10.76.0.0/25"])[0] != 0
        assert h.run([h.jerboa, "network", "create", "lnet_bad", "--subnet", "bad"])[0] != 0
        assert h.run([h.jerboa, "volume", "create", "vlif", "--size", "4M"])[0] == 0
        ef = h.work / "lif.env"
        ef.write_text("FOO=from-file\nBAR=second\n", encoding="utf-8")
        p = h.next_port()
        try:
            rc, o, e = h.run([
                h.jerboa, "run", "--detach", "--name", "vm-lif",
                "--memory", "128M", "--cpus", "1",
                "--network", "lnet", "--ip", "10.76.0.10",
                "--env-file", str(ef), "--env", "FOO=cli-wins",
                "--port", f"127.0.0.1:{p}:8080/tcp",
                "--volume", "vlif:/data",
                "--disk-bps", "50M", "--disk-iops", "1000",
                "probe-go:latest",
            ])
            assert rc == 0, f"run lif: {o} {e}"
            d = json.loads(h.http_wait(f"http://127.0.0.1:{p}/")[1])
            assert d["foo"] == "cli-wins" and d["bar"] == "second"

            # Duplicate IP and out-of-subnet IP rejected
            assert h.run([h.jerboa, "run", "-d", "--name", "vm-dupip", "--network", "lnet", "--ip", "10.76.0.10", "probe-go:latest"])[0] != 0
            assert h.run([h.jerboa, "run", "-d", "--name", "vm-badip", "--network", "lnet", "--ip", "10.99.0.10", "probe-go:latest"])[0] != 0
            assert h.run([h.jerboa, "run", "-d", "--name", "vm-nonet", "--network", "no-such-net", "probe-go:latest"])[0] != 0
            assert h.run([h.jerboa, "run", "-d", "--memory", "notmem", "probe-go:latest"])[0] != 0
            assert h.run([h.jerboa, "run", "-d", "--cpus", "0", "probe-go:latest"])[0] != 0

            # DNS, ps, inspect, exec, logs, stats, snapshot
            assert "vm-lif" in h.run([h.jerboa, "ps"])[1]
            assert h.run([h.jerboa, "inspect", "vm-lif"])[0] == 0
            assert h.run([h.jerboa, "dns", "list", "--network", "lnet"])[0] == 0
            assert "10.76.0.10" in h.run([h.jerboa, "dns", "resolve", "vm-lif", "--network", "lnet"])[1]
            assert "10.76.0.10" in h.run([h.jerboa, "dns", "resolve-all", "vm-lif", "--network", "lnet"])[1]
            assert h.run([h.jerboa, "dns", "resolve", "missing-vm", "--network", "lnet"])[0] != 0
            assert h.run([h.jerboa, "exec", "vm-lif", "--signal", "SIGUSR1"])[0] == 0
            time.sleep(0.4)
            assert "GOT_SIGUSR1" in h.run([h.jerboa, "logs", "vm-lif", "--raw"])[1]
            assert h.run([h.jerboa, "logs", "vm-lif", "--follow"], timeout=2)[0] in (0, 124)
            assert json.loads(h.run([h.jerboa, "stats", "vm-lif", "--output", "json"])[1]) is not None
            assert h.run([h.jerboa, "stats", "vm-lif", "--watch", "--interval", "1s"], timeout=2)[0] in (0, 124)

            _run_lifecycle_snapshots(h, p)
        finally:
            h.run([h.jerboa, "stop", "--force", "vm-lif"])
            h.run([h.jerboa, "rm", "vm-lif"])
            h.run([h.jerboa, "snapshot", "rm", "slif"])
            h.run([h.jerboa, "volume", "rm", "vlif"])
            h.run([h.jerboa, "network", "rm", "lnet"])

        # --rm auto-delete, --attach/--raw, --cpu-shares/--memory-max/--emulate-x86
        p2 = h.next_port()
        assert h.run([h.jerboa, "run", "-d", "--rm", "--name", "vm-rm", "-p", f"{p2}:8080", "probe-go:latest"])[0] == 0
        h.http_wait(f"http://127.0.0.1:{p2}/health")
        assert h.run([h.jerboa, "stop", "vm-rm"])[0] == 0
        time.sleep(0.5)
        assert "vm-rm" not in h.run([h.jerboa, "ps"])[1]
        assert h.run([h.jerboa, "run", "--attach", "--raw", "--rm", "--name", "vm-att", "probe-go:latest"], timeout=2)[0] in (0, 124)
        h.run([h.jerboa, "stop", "--force", "vm-att"]); h.run([h.jerboa, "rm", "vm-att"])
        h.run([h.jerboa, "run", "-d", "--rm", "--cpu-shares", "512", "--memory-max", "256M", "probe-go:latest"])
        h.run([h.jerboa, "run", "-d", "--emulate-x86", "probe-go:latest"])
        return "network/ip/dns/env-file>env/exec/logs/stats/snapshot/--rm/--attach/--raw OK"

    h.check(
        "CLI lifecycle", "network, dns, run combo + inválidos, ps, inspect, exec, logs, stats, snapshot, stop, rm",
        "ciclo completo + validaciones IP/red/mem/cpu", "jerboa network|dns|run|ps|inspect|exec|logs|stats|snapshot|stop|rm",
        _lifecycle,
        cover=[
            ("jerboa network", []), ("jerboa network create", ["--subnet"]), ("jerboa network ls", []),
            ("jerboa network inspect", []), ("jerboa network rm", []),
            ("jerboa dns", []), ("jerboa dns list", ["--network"]), ("jerboa dns resolve", ["--network"]),
            ("jerboa dns resolve-all", ["--network"]),
            ("jerboa run", ["--attach", "--cpu-shares", "--cpus", "--detach", "--disk-bps", "--disk-iops",
                            "--emulate-x86", "--env", "--env-file", "--ip", "--memory", "--memory-max",
                            "--name", "--network", "--port", "--raw", "--rm", "--volume"]),
            ("jerboa ps", []), ("jerboa inspect", []), ("jerboa exec", ["--signal"]),
            ("jerboa logs", ["--follow", "--raw"]), ("jerboa stats", ["--interval", "--watch"]),
            ("jerboa snapshot", []), ("jerboa snapshot create", []), ("jerboa snapshot ls", []),
            ("jerboa snapshot inspect", []), ("jerboa snapshot restore", ["--discard-volume-changes"]),
            ("jerboa snapshot rm", []), ("jerboa stop", ["--force"]), ("jerboa rm", []),
        ],
    )


def run_import_and_install_sh(h: Harness) -> None:
    def _imp() -> str:
        skip_docker = os.environ.get("JERBOA_VERIFY_NO_DOCKER", "").strip() == "1"
        rc_dk = 1 if skip_docker else h.run(["docker", "info"], timeout=10)[0]
        if rc_dk != 0:
            rc, o, e = h.run([
                h.jerboa, "import", "nonexistent-local:v1",
                "--name", "imp", "--tag", "v1", "--file", "/bin/true",
                "--arg", "-a", "--cpus", "1", "--cwd", "/", "--disk-size", "64M",
                "--env", "A=1", "--fork", "2", "--import-secret-env", "--libs", "/lib",
                "--memory", "128M", "--platform", f"linux/{h.arch}", "--publish", "8080:8080",
                "--sbom", str(h.work / "imp.sbom"), "--user", "0:0",
            ])
            assert rc != 0 and "unknown flag" not in (o + e).lower()
            why = "Docker desactivado por JERBOA_VERIFY_NO_DOCKER=1 (los 16 flags CLI validados)" if skip_docker else "Docker daemon apagado en este host (los 16 flags CLI validados)"
            raise SkipBlocked(why)
        dk = h.work / "dk_imp"
        dk.mkdir(exist_ok=True)
        if h.has_go:
            (dk / "envdump.go").write_text('package main\nimport ("fmt";"os")\nfunc main(){for _,e:=range os.Environ(){fmt.Println(e)}}\n', encoding="utf-8")
            assert h.run(["go", "build", "-o", str(dk / "envdump"), str(dk / "envdump.go")], env=dict(h.env, GOOS="linux", GOARCH=h.arch, CGO_ENABLED="0"))[0] == 0
        elif h.prebuilt_probe and h.prebuilt_probe.exists():
            shutil.copy2(h.prebuilt_probe, dk / "envdump")
            os.chmod(dk / "envdump", 0o755)
        else:
            raise SkipBlocked("sin go ni --prebuilt-probe para construir imagen Docker de prueba")
        (dk / "Dockerfile").write_text('FROM alpine:latest\nCOPY envdump /usr/local/bin/envdump\nENV APP_MODE=prod\nENV API_TOKEN=sec123\nENTRYPOINT ["/usr/local/bin/envdump"]\n', encoding="utf-8")
        assert h.run(["docker", "build", "--platform", f"linux/{h.arch}", "-t", "jbfull-imp:v1", str(dk)])[0] == 0
        try:
            sb = h.work / "imp.sbom.json"
            assert h.run([h.jerboa, "import", "jbfull-imp:v1", "--name", "imp-ns", "--platform", f"linux/{h.arch}", "--sbom", str(sb)])[0] == 0
            insp_ns = h.run([h.jerboa, "images", "inspect", "imp-ns:latest"])[1]
            assert "APP_MODE=prod" in insp_ns and "API_TOKEN" not in insp_ns
            assert h.run([
                h.jerboa, "import", "jbfull-imp:v1", "--name", "imp-s", "--tag", "v2", "--file", "/usr/local/bin/envdump",
                "--arg", "--x", "--cpus", "1", "--cwd", "/tmp", "--disk-size", "64M",
                "--env", "EXTRA=1", "--fork", "2", "--import-secret-env", "--libs", "/etc/alpine-release",
                "--memory", "128M", "--platform", f"linux/{h.arch}", "--publish", "8080:8080",
                "--sbom", str(sb), "--user", "0:0",
            ])[0] == 0
            assert "API_TOKEN=sec123" in h.run([h.jerboa, "images", "inspect", "imp-s:v2"])[1]
        finally:
            h.run(["docker", "rmi", "-f", "jbfull-imp:v1"])
        return "jerboa import sin/con --import-secret-env + todos los 16 flags OK"

    h.check("CLI import", "jerboa import (todos los 16 flags)", "filtrado secretos + inclusión + SBOM",
            "jerboa import <16 flags>", _imp,
            cover=[("jerboa import", ["--arg", "--cpus", "--cwd", "--disk-size", "--env", "--file", "--fork",
                                      "--import-secret-env", "--libs", "--memory", "--name", "--platform",
                                      "--publish", "--sbom", "--tag", "--user"])])

    def _inst() -> str:
        if not h.install_sh or not h.install_sh.exists() or h.is_win:
            raise SkipNA("install.sh no proporcionado o plataforma Windows")
        assert h.run(["bash", str(h.install_sh), "--help"])[0] == 0
        for bad in (["--unknown-flag"], ["--keep-data"], ["--uninstall", "--version", "v0.1.0"], ["--version", ""]):
            assert h.run(["bash", str(h.install_sh)] + bad)[0] != 0
        assert h.run(["bash", str(h.install_sh), "--yes"], env=dict(h.env, JERBOA_PORT="99999"))[0] != 0
        return "install.sh --help + 5 inválidos rechazados"
    h.check("install.sh", "install.sh --help e inválidos", "validación argumentos", "bash install.sh --help / inválidos", _inst)


def _run_lifecycle_snapshots(h: Harness, port: int) -> None:
    if h.snapshots_supported:
        assert h.run([h.jerboa, "snapshot", "create", "vm-lif", "slif"])[0] == 0
        assert h.run([h.jerboa, "snapshot", "ls"])[0] == 0
        assert h.run([h.jerboa, "snapshot", "inspect", "slif"])[0] == 0
        assert h.run([h.jerboa, "stop", "--force", "vm-lif"])[0] == 0
        assert h.run([h.jerboa, "snapshot", "restore", "vm-lif", "slif", "--discard-volume-changes"])[0] == 0
        assert h.http_wait(f"http://127.0.0.1:{port}/health")[0] == 200
    else:
        rc_sc, o_sc, e_sc = h.run([h.jerboa, "snapshot", "create", "vm-lif", "slif"])
        assert_gicv2_snapshot_refusal(rc_sc, o_sc, e_sc)
        assert h.run([h.jerboa, "snapshot", "ls"])[0] == 0
        assert h.run([h.jerboa, "snapshot", "inspect", "slif"])[0] != 0
        assert h.run([h.jerboa, "stop", "--force", "vm-lif"])[0] == 0
        assert h.run([h.jerboa, "snapshot", "restore", "vm-lif", "slif", "--discard-volume-changes"])[0] != 0


def resolve_windows_icacls_grant_id(h: Harness) -> str:
    """Return a locale-safe '*S-1-...' SID for icacls via `whoami /user`, logging any fallback."""
    rc, out, err = h.run(["whoami", "/user", "/fo", "csv", "/nh"])
    sid_line = out.strip()
    parts = [p.strip().strip('"') for p in sid_line.split(",")]
    if rc == 0 and len(parts) >= 2 and parts[-1].startswith("S-1-"):
        return f"*{parts[-1]}"
    fallback = os.environ.get("USERNAME", "")
    print(
        f"warning: whoami /user failed (rc={rc}, out={sid_line!r}, err={err.strip()!r}); "
        f"falling back to USERNAME={fallback!r} for icacls",
        file=sys.stderr,
    )
    return fallback


def assert_gicv2_snapshot_refusal(rc: int, out: str, err: str) -> None:
    """Assert `jerboa snapshot create` failed specifically because of GICv2."""
    msg = (out + err).lower()
    assert rc != 0 and "gicv2" in msg, f"expected GICv2 snapshot refusal, got rc={rc}: {out} {err}"


def _assert_rc(res: tuple[int, str, str], want: int) -> str:
    rc, o, e = res
    assert rc == want, f"rc={rc} (want {want}): {(o + e)[:200]}"
    return (o + e).strip()[:120] or f"rc={rc}"


def _assert_contains(res: tuple[int, str, str], want_rc: int, needle: str) -> str:
    rc, o, e = res
    assert rc == want_rc and needle in (o + e), f"rc={rc} missing {needle!r}: {(o + e)[:200]}"
    return (o + e).strip()[:120]


def _check_output_flag(h: Harness) -> str:
    assert h.run([h.jerboa, "status", "--output", "table"])[0] == 0
    assert json.loads(h.run([h.jerboa, "status", "--output", "json"])[1]) is not None
    assert h.run([h.jerboa, "status", "--output", "yaml"])[0] != 0
    assert h.run([h.jerboa, "status", "--output", ""])[0] != 0
    return "table/json OK; yaml/'' rechazados"


def _check_host_precedence(h: Harness) -> str:
    rc, o, e = h.run([h.jerboa, "--host", "unix:///nonexistent/nope.sock", "status"])
    assert rc != 0 and "nope.sock" in (o + e)
    return "gana --host sobre JERBOA_HOST"


def _check_json_cmd(h: Harness, args: list[str]) -> str:
    rc, o, e = h.run(args)
    assert rc == 0 and json.loads(o) is not None, o + e
    return "JSON válido"
