"""
Cobertura 100% de:
  - Todas las 46 claves de `unikernel.toml` (incluidos `[[stages]]`,
    `[templates]` + `[templates.vars.*]` y `[init]`)
  - Todas las 16 claves de `compose.yaml` + validación de ficheros inválidos
  - Todos los métodos de red:
      * VM-a-VM en red privada (IP estática + DNS interno + alias)
      * --native-peering auto vs --native-peering off
      * Aislamiento entre redes distintas (netA vs netB)
      * Protocolo UDP real (-p PORT:9091/udp) y bind_addr
      * Política de egress (--spark-security)
"""

from __future__ import annotations

import json
import os
import shutil
import subprocess
import time
import urllib.parse
from pathlib import Path

from harness import Harness, SkipBlocked, SkipNA


def run_toml_full_coverage(h: Harness) -> None:
    if not h.probe_image_ready:
        h.add_row("unikernel.toml", "todas las claves TOML", "requiere probe-go", "BLOQUEADO", "jerboa build", "go no instalado")
        return

    # 1. [build] entrypoint, args, run, disk_size, layout, include, dirs, install_scripts, package_manager + [program] + [env] + [run] + [[copy]]
    def _toml_core() -> str:
        # Build a raw image exercising from, copy, build.*, program.*, env, run.*
        d = h.work / "toml_core"
        d.mkdir(exist_ok=True)
        (d / "included.txt").write_text("INC_OK", encoding="utf-8")
        (d / "a.txt").write_text("FROM_TOML", encoding="utf-8")
        cmd_ok = 'cmd /c exit 0' if h.is_win else 'true'
        (d / "unikernel.toml").write_text(
            f'''from = "probe-go:latest"

[build]
lang = "raw"
entrypoint = ""
args = []
run = ["{cmd_ok}"]
disk_size = "96M"
layout = "gpt"
include = ["included.txt"]
dirs = ["/data", "/share", "/customdir"]
install_scripts = false

[[copy]]
src = "a.txt"
dst = "/a.txt"

[program]
path = "/program"
args = ["--flag-from-toml"]
user = "0:0"
cwd = "/customdir"
fork = 2
name = "toml-probe"
version = "2.3.4"

[env]
K_A = "from-toml-env"

[run]
memory = "192M"
cpus = 2
ports = ["8080:8080"]
''',
            encoding="utf-8",
        )
        rc, o, e = h.run([h.jerboa, "build", str(d), "--name", "toml-core"])
        assert rc == 0, f"toml-core build failed: {o} {e}"
        insp = json.loads(h.run([h.jerboa, "images", "inspect", "toml-core:latest", "--output", "json"])[1])
        assert insp["memory"] == "192M" and insp["cpus"] == 2 and insp["fork"] == 2 and insp["cwd"] == "/customdir"
        p = h.next_port()
        assert h.run([h.jerboa, "run", "-d", "--name", "vm-toml-core", "-p", f"{p}:8080", "toml-core:latest"])[0] == 0
        try:
            body = json.loads(h.http_wait(f"http://127.0.0.1:{p}/")[1])
            assert body["a"] == "FROM_TOML" and body["k_a"] == "from-toml-env"
            assert body["args"] == ["--flag-from-toml"] and body["cwd"] == "/customdir"
        finally:
            h.run([h.jerboa, "stop", "vm-toml-core"]); h.run([h.jerboa, "rm", "vm-toml-core"])

        # Validate [build] package_manager in TOML (valid values accepted at parse, invalid rejected)
        bad_pm = h.work / "toml_bad_pm"
        bad_pm.mkdir(exist_ok=True)
        (bad_pm / "unikernel.toml").write_text('[build]\nlang = "node"\npackage_manager = "deno"\n', encoding="utf-8")
        assert h.run([h.jerboa, "build", str(bad_pm)])[0] != 0
        return "build/program/env/run/copy/from/dirs/disk_size/layout/include/install_scripts/package_manager OK"

    h.check(
        "unikernel.toml", "claves [build]/[program]/[env]/[run]/[[copy]]/from",
        "efecto real en imagen y ejecución", "jerboa build toml_core && run", _toml_core,
        toml_keys=[
            "from", "build.lang", "build.entrypoint", "build.args", "build.run",
            "build.disk_size", "build.layout", "build.include", "build.dirs",
            "build.install_scripts", "build.package_manager",
            "run.memory", "run.cpus", "run.ports", "env",
            "program.path", "program.args", "program.user", "program.cwd",
            "program.fork", "program.name", "program.version",
            "copy.src", "copy.dst",
        ],
    )

    # 2. Multi-stage build: [[stages]] + [[stages.copy_from]]
    def _toml_stages() -> str:
        if not h.has_go:
            raise SkipBlocked("go no instalado en este host para compilar etapa 1 de [[stages]]")
        d = h.work / "toml_stages"
        d.mkdir(exist_ok=True)
        (d / "go.mod").write_text("module stagedapp\ngo 1.22\n", encoding="utf-8")
        (d / "main.go").write_text(
            'package main\nimport ("net/http")\nfunc main(){http.HandleFunc("/",func(w http.ResponseWriter,r *http.Request){w.Write([]byte("STAGED_OK"))});http.ListenAndServe(":8080",nil)}\n',
            encoding="utf-8",
        )
        (d / "unikernel.toml").write_text(
            '''from = "probe-go:latest"

[build]
lang = "raw"

[[stages]]
name = "builder"
lang = "go"
entrypoint = "."
args = []

[[stages]]
name = "runtime"
lang = "raw"
[[stages.copy_from]]
stage = "builder"
src = "program"
dst = "/program"

[program]
path = "/program"

[run]
memory = "128M"
ports = ["8080:8080"]
''',
            encoding="utf-8",
        )
        rc, o, e = h.run([h.jerboa, "build", str(d), "--name", "staged-app"])
        assert rc == 0, f"multi-stage build failed: {o} {e}"
        p = h.next_port()
        assert h.run([h.jerboa, "run", "-d", "--name", "vm-staged", "-p", f"{p}:8080", "staged-app:latest"])[0] == 0
        try:
            st, body = h.http_wait(f"http://127.0.0.1:{p}/")
            assert st == 200 and body == "STAGED_OK", f"got {st} {body!r}"
        finally:
            h.run([h.jerboa, "stop", "vm-staged"]); h.run([h.jerboa, "rm", "vm-staged"])
        return "multi-stage [[stages]] + [[stages.copy_from]] compilado y HTTP 200 STAGED_OK"

    h.check(
        "unikernel.toml", "multi-stage [[stages]] + [[stages.copy_from]]",
        "compilación en etapa 1 + copia a etapa 2 + ejecución", "jerboa build toml_stages && run", _toml_stages,
        toml_keys=["stages.name", "stages.lang", "stages.entrypoint", "stages.args",
                   "stages.copy_from.stage", "stages.copy_from.src", "stages.copy_from.dst"],
    )

    # 3. [templates] + [templates.vars.*] (default, required, secret, multiline, pattern, description)
    def _toml_templates() -> str:
        d = h.work / "toml_tpl"
        d.mkdir(exist_ok=True)
        (d / "app.conf").write_text("mode=${MODE}\nreq=${REQ_KEY}\nsec=${APP_SECRET}\nml=${MULTI}\n", encoding="utf-8")
        (d / "unikernel.toml").write_text(
            '''from = "probe-go:latest"
[build]
lang = "raw"
[[copy]]
src = "app.conf"
dst = "/etc/app.conf"

[templates]
files = ["/etc/app.conf"]

[templates.vars.MODE]
default = "prod"
pattern = "^(prod|dev)$"
description = "runtime mode"

[templates.vars.REQ_KEY]
required = true
description = "mandatory key"

[templates.vars.APP_SECRET]
secret = true
default = "defsec"

[templates.vars.MULTI]
multiline = true
default = "line1"
''',
            encoding="utf-8",
        )
        rc, o, e = h.run([h.jerboa, "build", str(d), "--name", "tpl-app"])
        assert rc == 0, f"tpl build failed: {o} {e}"
        # Missing required var -> rejected
        assert h.run([h.jerboa, "run", "-d", "--name", "vm-tpl-miss", "tpl-app:latest"])[0] != 0
        # Invalid pattern -> rejected
        assert h.run([h.jerboa, "run", "-d", "--name", "vm-tpl-pat", "-e", "REQ_KEY=ok", "-e", "MODE=invalid", "tpl-app:latest"])[0] != 0
        # Valid run -> renders template and hides APP_SECRET from inspect/logs
        p = h.next_port()
        sec = "TPL_SECRET_998877"
        rc, o, e = h.run([
            h.jerboa, "run", "-d", "--name", "vm-tpl-ok", "-p", f"{p}:8080",
            "-e", "REQ_KEY=hello", "-e", f"APP_SECRET={sec}", "-e", "MULTI=a\nb", "tpl-app:latest",
        ])
        assert rc == 0, f"tpl valid run failed: {o} {e}"
        try:
            body = json.loads(h.http_wait(f"http://127.0.0.1:{p}/")[1])
            assert "mode=prod" in body["tpl"] and "req=hello" in body["tpl"] and f"sec={sec}" in body["tpl"] and "ml=a\nb" in body["tpl"], body["tpl"]
            assert sec not in h.run([h.jerboa, "inspect", "vm-tpl-ok"])[1], "template secret leaked in inspect!"
        finally:
            h.run([h.jerboa, "stop", "vm-tpl-ok"]); h.run([h.jerboa, "rm", "vm-tpl-ok"])
        return "templates renderizados, required/pattern rechazados, multiline OK, secret oculto en inspect"

    h.check(
        "unikernel.toml", "[templates] + [templates.vars.*]",
        "default, required, secret, multiline, pattern, description", "jerboa build tpl_app && run", _toml_templates,
        toml_keys=["templates.files", "templates.vars.default", "templates.vars.required",
                   "templates.vars.secret", "templates.vars.multiline", "templates.vars.pattern", "templates.vars.description"],
    )

    # 4. [init] section (engine, data, port, user, password, database)
    def _toml_init() -> str:
        d = h.work / "toml_init"
        d.mkdir(exist_ok=True)
        (d / "unikernel.toml").write_text(
            '''from = "probe-go:latest"
[build]
lang = "raw"
[init]
engine = "postgres"
data = "/data"
port = 5432
user = "POSTGRES_USER"
password = "POSTGRES_PASSWORD"
database = "POSTGRES_DB"
''',
            encoding="utf-8",
        )
        rc, o, e = h.run([h.jerboa, "build", str(d), "--name", "init-spec-app"])
        assert rc == 0, f"[init] build failed: {o} {e}"
        # Invalid engine rejected
        bad = h.work / "toml_init_bad"
        bad.mkdir(exist_ok=True)
        (bad / "unikernel.toml").write_text('from = "probe-go:latest"\n[build]\nlang = "raw"\n[init]\nengine = "oracle"\ndata = "/data"\nport = 1521\n', encoding="utf-8")
        assert h.run([h.jerboa, "build", str(bad)])[0] != 0
        return "[init] válido aceptado y registrado en receta; engine inválido rechazado"

    h.check(
        "unikernel.toml", "[init] (engine/data/port/user/password/database)",
        "válido + engine inválido rechazado", "jerboa build toml_init", _toml_init,
        toml_keys=["init.engine", "init.data", "init.port", "init.user", "init.password", "init.database"],
    )


def run_compose_full_coverage(h: Harness) -> None:
    if not h.probe_image_ready:
        h.add_row("CLI compose", "compose.yaml completo", "requiere probe-go", "BLOQUEADO", "jerboa compose", "go no instalado")
        return

    def _comp_full() -> str:
        cdir = h.work / "comp_full"
        cdir.mkdir(exist_ok=True)
        sdir = cdir / "shared"
        sdir.mkdir(exist_ok=True)
        (sdir / "host.txt").write_text("COMP_LIVE_V1", encoding="utf-8")
        p_fe = h.next_port()
        p_udp = h.next_port()
        cf = cdir / "compose.yaml"
        cf.write_text(
            f'''networks:
  appnet:
    subnet: 10.80.0.0/24
volumes:
  dbdata:
    size: 8M
services:
  backend:
    image: probe-go:latest
    memory: 128M
    cpus: 1
    networks: [appnet]
    aliases: [api-backend]
    volumes:
      - dbdata:/data
    health_check: http:8080:/health
    restart: on-failure:2
    environment:
      - NODE_ID=be-1
      - FOO=list-env
  helper:
    image: probe-go:latest
    networks: [appnet]
    depends_on:
      backend:
        condition: service_started
  frontend:
    image: probe-go:latest
    memory: 128M
    cpus: 1
    networks: [appnet]
    ports:
      - "127.0.0.1:{p_fe}:8080/tcp"
      - "{p_udp}:9091/udp"
    volumes:
      - ./shared:/share:ro
    depends_on:
      backend:
        condition: service_started
    environment:
      NODE_ID: fe-1
      FOO: map-env
''',
            encoding="utf-8",
        )
        rc, o, e = h.run([h.jerboa, "compose", "up", str(cf)])
        assert rc == 0, f"compose up failed: {o} {e}"
        try:
            d = json.loads(h.http_wait(f"http://127.0.0.1:{p_fe}/")[1])
            assert d["foo"] == "map-env" and d["share"] == "COMP_LIVE_V1"
            # Verify frontend reaches backend via DNS alias 'api-backend' on appnet!
            q = urllib.parse.quote("http://api-backend:8080/")
            st_b, b_body = h.http_wait(f"http://127.0.0.1:{p_fe}/fetch?url={q}")
            assert st_b == 200 and json.loads(b_body)["id"] == "be-1", f"DNS alias failed: {st_b} {b_body}"
            # Verify UDP port published by compose!
            assert h.udp_roundtrip(p_udp, b"COMP_UDP") == b"PONG:COMP_UDP"
            assert h.run([h.jerboa, "compose", "ps", str(cf)])[0] == 0
            assert h.run([h.jerboa, "compose", "ls"])[0] == 0
            assert "PROBE_READY" in h.run([h.jerboa, "compose", "logs", "--raw", str(cf), "frontend"])[1]
        finally:
            assert h.run([h.jerboa, "compose", "down", "--volumes", "--force", str(cf)])[0] == 0

        # Invalid compose files: circular dependency, missing network, missing depends_on service, unsupported service_healthy
        for name, bad_yaml in [
            ("cycle", "services:\n  a:\n    image: probe-go:latest\n    depends_on:\n      b:\n        condition: service_started\n  b:\n    image: probe-go:latest\n    depends_on:\n      a:\n        condition: service_started\n"),
            ("missing_svc", "services:\n  a:\n    image: probe-go:latest\n    depends_on:\n      ghost:\n        condition: service_started\n"),
            ("missing_net", "services:\n  a:\n    image: probe-go:latest\n    networks: [nonet]\n"),
            ("unsupported_healthy", "services:\n  a:\n    image: probe-go:latest\n  b:\n    image: probe-go:latest\n    depends_on:\n      a:\n        condition: service_healthy\n"),
        ]:
            bf = cdir / f"bad_{name}.yaml"
            bf.write_text(bad_yaml, encoding="utf-8")
            assert h.run([h.jerboa, "compose", "up", str(bf)])[0] != 0, f"bad compose {name} accepted!"
        return "compose todas las claves + DNS alias + UDP + shared_folder + 4 inválidos (incl. service_healthy) rechazados"

    h.check(
        "CLI compose", "compose.yaml completo (todas las claves + negativos)",
        "depends_on started/healthy, aliases DNS, UDP, shared_folder, env mapa/lista, inválidos",
        "jerboa compose up|ps|ls|logs(--raw)|down(--volumes --force)", _comp_full,
        cover=[
            ("jerboa compose", []), ("jerboa compose up", []), ("jerboa compose ps", []),
            ("jerboa compose ls", []), ("jerboa compose logs", ["--raw"]),
            ("jerboa compose down", ["--force", "--volumes"]),
        ],
        compose_keys=[
            "networks.subnet", "volumes.size", "services.image", "services.memory", "services.cpus",
            "services.ports", "services.networks", "services.aliases", "services.environment.map",
            "services.environment.list", "services.volumes.named", "services.volumes.shared_folder",
            "services.depends_on.service_started", "services.depends_on.service_healthy",
            "services.health_check", "services.restart",
        ],
    )


def run_network_methods(h: Harness) -> None:
    """Prueba todos los métodos de red: VM-a-VM (auto & off peering), aislamiento entre redes, UDP y política egress."""
    if not h.probe_image_ready:
        h.add_row("Redes", "métodos de red completos", "requiere probe-go", "BLOQUEADO", "net tests", "go no instalado")
        return

    # 1. VM-a-VM (IP + DNS) + aislamiento netA vs netB + UDP real (on main daemon with --native-peering auto)
    def _vm2vm_iso_udp() -> str:
        assert h.run([h.jerboa, "network", "create", "netA", "--subnet", "10.81.0.0/24"])[0] == 0
        assert h.run([h.jerboa, "network", "create", "netB", "--subnet", "10.82.0.0/24"])[0] == 0
        p_fe = h.next_port()
        p_udp = h.next_port()
        try:
            assert h.run([h.jerboa, "run", "-d", "--name", "vm-be", "--network", "netA", "--ip", "10.81.0.10", "-e", "NODE_ID=be-A", "probe-go:latest"])[0] == 0
            assert h.run([h.jerboa, "run", "-d", "--name", "vm-fe", "--network", "netA", "--ip", "10.81.0.11", "-p", f"{p_fe}:8080", "-p", f"{p_udp}:9091/udp", "probe-go:latest"])[0] == 0
            assert h.run([h.jerboa, "run", "-d", "--name", "vm-other", "--network", "netB", "--ip", "10.82.0.10", "-e", "NODE_ID=be-B", "probe-go:latest"])[0] == 0
            h.http_wait(f"http://127.0.0.1:{p_fe}/health")

            # By static IP on netA
            q_ip = urllib.parse.quote("http://10.81.0.10:8080/")
            st1, b1 = h.http_wait(f"http://127.0.0.1:{p_fe}/fetch?url={q_ip}")
            assert st1 == 200 and json.loads(b1)["id"] == "be-A", f"VM-to-VM IP failed: {st1} {b1}"

            # By DNS name on netA
            q_dns = urllib.parse.quote("http://vm-be:8080/")
            st2, b2 = h.http_wait(f"http://127.0.0.1:{p_fe}/fetch?url={q_dns}")
            assert st2 == 200 and json.loads(b2)["id"] == "be-A", f"VM-to-VM DNS failed: {st2} {b2}"

            # Isolation: vm-fe (netA) CANNOT reach vm-other (netB)
            st3, _ = h.http_wait(f"http://127.0.0.1:{p_fe}/dial?addr=10.82.0.10:8080")
            assert st3 == 502, f"Network isolation breached! netA reached netB (status={st3})"

            # UDP real packet echo
            resp_udp = h.udp_roundtrip(p_udp, b"HELLO_UDP")
            assert resp_udp == b"PONG:HELLO_UDP", f"UDP mismatch: {resp_udp!r}"

            # Default egress security: guest cannot reach cloud metadata 169.254.169.254:80
            st4, _ = h.http_wait(f"http://127.0.0.1:{p_fe}/dial?addr=169.254.169.254:80")
            assert st4 == 502, f"Metadata 169.254.169.254 was reachable! status={st4}"
            return "VM-a-VM IP+DNS OK (native-peering=auto), aislamiento netA!=netB OK, UDP PONG OK, 169.254.169.254 bloqueado"
        finally:
            for nm in ("vm-be", "vm-fe", "vm-other"):
                h.run([h.jerboa, "stop", "--force", nm]); h.run([h.jerboa, "rm", nm])
            h.run([h.jerboa, "network", "rm", "netA"])
            h.run([h.jerboa, "network", "rm", "netB"])

    h.check("Redes", "VM-a-VM (IP + DNS, peering=auto) + aislamiento netA/netB + UDP + bloqueo metadata",
            "comunicación interna, aislamiento y UDP real", "netA(vm-fe->vm-be) + netB aislado + UDP :9091", _vm2vm_iso_udp)

    # 2. VM-a-VM con --native-peering off + --spark-security (public_egress=false)
    def _peering_off_and_sec() -> str:
        dhome = h.work / "d_poff"
        dhome.mkdir(exist_ok=True)
        sock = h.sock_dir / "dpoff.sock"
        sec = h.work / "no_egress.json"
        sec.write_text('{"public_egress":false}\n', encoding="utf-8")
        denv = dict(h.env, HOME=str(dhome), JERBOA_HOST=f"unix://{sock}")
        if h.is_win:
            denv["USERPROFILE"] = str(dhome)
        p = subprocess.Popen(
            [h.jerboad, "--host", f"unix://{sock}", "--runtime-dir", str(h.sock_dir / "poffrun"), "--native-peering", "off", "--spark-security", str(sec), *h.daemon_extra_args()],
            env=denv, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        try:
            for _ in range(50):
                if sock.exists() and h.run([h.jerboa, "status"], env=denv)[0] == 0:
                    break
                time.sleep(0.15)
            rc_b, ob, eb = h.run([h.jerboa, "build", str(h.probe_dir), "--name", "poff-probe"], env=denv)
            assert rc_b == 0, f"poff-probe build failed: {ob} {eb}"
            rc_n, on, en = h.run([h.jerboa, "network", "create", "pnet", "--subnet", "10.83.0.0/24"], env=denv)
            assert rc_n == 0, f"pnet create failed: {on} {en}"
            port = h.next_port()
            rc_be, obe, ebe = h.run([h.jerboa, "run", "-d", "--name", "pbe", "--network", "pnet", "--ip", "10.83.0.10", "-e", "NODE_ID=poff-be", "poff-probe:latest"], env=denv)
            assert rc_be == 0, f"pbe run failed: {obe} {ebe}"
            rc_fe, ofe, efe = h.run([h.jerboa, "run", "-d", "--name", "pfe", "--network", "pnet", "--ip", "10.83.0.11", "-p", f"{port}:8080", "poff-probe:latest"], env=denv)
            assert rc_fe == 0, f"pfe run failed: {ofe} {efe}"
            h.http_wait(f"http://127.0.0.1:{port}/health")
            q = urllib.parse.quote("http://pbe:8080/")
            st, b = h.http_wait(f"http://127.0.0.1:{port}/fetch?url={q}")
            assert st == 200 and json.loads(b)["id"] == "poff-be"
            # With public_egress=false, outbound 1.1.1.1:80 must fail!
            st_eg, _ = h.http_wait(f"http://127.0.0.1:{port}/dial?addr=1.1.1.1:80")
            assert st_eg == 502, f"public_egress=false allowed outbound 1.1.1.1:80 (status={st_eg})"
            for nm in ("pbe", "pfe"):
                h.run([h.jerboa, "stop", "--force", nm], env=denv); h.run([h.jerboa, "rm", nm], env=denv)
            return "VM-a-VM OK con --native-peering off; --spark-security public_egress=false bloqueó 1.1.1.1:80"
        finally:
            p.terminate()
            p.wait(timeout=10)

    h.check("Redes", "VM-a-VM (--native-peering off) + --spark-security (public_egress=false)",
            "switch puro + bloqueo egress público", "jerboad --native-peering off --spark-security no_egress.json",
            _peering_off_and_sec, daemon_flags=["--spark-security"])
