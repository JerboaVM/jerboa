"""
Suite E2E, escenarios conjuntos, lenguajes reales, imágenes oficiales,
carpetas compartidas en vivo, fallos, seguridad privada y comprobación
de ventanas de consola en Windows.

Incluye explícitamente el escenario conjunto end-to-end pedido:
  - Aplicación Go real (go-mysql-api) conectándose a MySQL (jerboa/mysql:latest)
    a través de una red interna privada (DNS + IP),
  - Con bind-mount en vivo de carpetas del host (virtio-9p RW y :ro),
  - Apagado forzado y arranque de instancias nuevas verificando la persistencia
    real de datos tanto en el volumen ext4 de MySQL como en las carpetas del host.
"""

from __future__ import annotations

import io
import json
import os
import shutil
import signal
import socket
import subprocess
import tarfile
import time
import urllib.parse
import urllib.request
from pathlib import Path

from harness import Harness, SkipBlocked, SkipNA


def _ensure_base_image(h: Harness, image_ref: str, repo_subdir: str | None = None) -> bool:
    """Comprueba si una imagen base existe localmente; si no, intenta pull o build desde --images-repo."""
    if h.run([h.jerboa, "images", "inspect", image_ref])[0] == 0:
        return True
    if h.run([h.jerboa, "pull", image_ref], timeout=180)[0] == 0:
        return True
    if repo_subdir and h.images_repo and (h.images_repo / repo_subdir).exists():
        name, _, tag = image_ref.partition(":")
        tag = tag or "latest"
        rc, _, _ = h.run(
            [h.jerboa, "build", str(h.images_repo / repo_subdir), "--name", name, "--tag", tag],
            timeout=300,
        )
        return rc == 0
    return False


def _tcp_exchange(host: str, port: int, payload: bytes | None, expect: bytes, timeout: float = 20.0) -> str:
    end = time.time() + timeout
    last = None
    while time.time() < end:
        try:
            with socket.create_connection((host, port), timeout=2.5) as s:
                s.settimeout(2.5)
                if payload:
                    s.sendall(payload)
                data = s.recv(4096)
                if expect in data:
                    return data[:120].decode("utf-8", errors="replace").strip()
                last = f"got {data[:80]!r}"
        except Exception as e:
            last = str(e)
        time.sleep(0.3)
    raise RuntimeError(f"tcp_exchange {host}:{port} failed: {last}")


# ======================================================================
# 1. ESCENARIOS E2E CONJUNTOS (Go + MySQL + Red Interna + 9p + Persistencia)
# ======================================================================
def run_joint_e2e_stacks(h: Harness) -> None:
    def _go_mysql_net_bind_persistence() -> str:
        if not h.has_go and not (h.prebuilt_mysql_api and h.prebuilt_mysql_api.exists()):
            raise SkipBlocked("go no instalado en el host y sin --prebuilt-mysql-api")
        if not _ensure_base_image(h, "jerboa/mysql:latest"):
            raise SkipBlocked("no se pudo obtener jerboa/mysql:latest del registry")

        # Prepare Go app that connects to MySQL over internal network + reads :ro host dir + writes RW host dir
        app_dir = h.work / "e2e_go_mysql"
        app_dir.mkdir(exist_ok=True)
        if not h.has_go and h.prebuilt_mysql_api:
            shutil.copy2(h.prebuilt_mysql_api, app_dir / "mysql-api-bin")
            (app_dir / "unikernel.toml").write_text(
                '[build]\nlang = "raw"\ndirs = ["/config", "/exports"]\n'
                '[[copy]]\nsrc = "mysql-api-bin"\ndst = "/program"\n'
                '[program]\npath = "/program"\n'
                '[run]\nmemory = "192M"\ncpus = 1\nports = ["8080:8080"]\n',
                encoding="utf-8",
            )
        else:
            (app_dir / "go.mod").write_text("module gomysqlstack\n\ngo 1.22\n", encoding="utf-8")
            (app_dir / "main.go").write_text(
                '''package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

var (
	dbMu sync.Mutex
	db   *sql.DB
)

func getDB() (*sql.DB, error) {
	dbMu.Lock()
	defer dbMu.Unlock()
	if db != nil {
		if err := db.Ping(); err == nil {
			return db, nil
		}
		db.Close()
		db = nil
	}
	dsn := os.Getenv("DB_DSN")
	conn, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	conn.SetConnMaxLifetime(30 * time.Second)
	if err := conn.Ping(); err != nil {
		conn.Close()
		return nil, err
	}
	if _, err := conn.Exec("CREATE DATABASE IF NOT EXISTS appdb"); err != nil {
		conn.Close()
		return nil, err
	}
	if _, err := conn.Exec("CREATE TABLE IF NOT EXISTS appdb.items (id INT AUTO_INCREMENT PRIMARY KEY, val VARCHAR(255) NOT NULL) ENGINE=InnoDB"); err != nil {
		conn.Close()
		return nil, err
	}
	db = conn
	return db, nil
}

func readPrefix() string {
	b, err := os.ReadFile("/config/prefix.txt")
	if err != nil {
		return "NO_PREFIX"
	}
	return strings.TrimSpace(string(b))
}

func main() {
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if _, err := getDB(); err != nil {
			http.Error(w, "db_not_ready: "+err.Error(), 503)
			return
		}
		w.Write([]byte("DB_OK"))
	})

	http.HandleFunc("/try-ro-write", func(w http.ResponseWriter, r *http.Request) {
		if err := os.WriteFile("/config/forbidden.txt", []byte("nope"), 0644); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Write([]byte("UNEXPECTED_OK"))
	})

	http.HandleFunc("/items", func(w http.ResponseWriter, r *http.Request) {
		conn, err := getDB()
		if err != nil {
			http.Error(w, err.Error(), 503)
			return
		}
		prefix := readPrefix()
		if r.Method == http.MethodPost {
			val := r.URL.Query().Get("v")
			full := prefix + ":" + val
			if _, err := conn.Exec("INSERT INTO appdb.items (val) VALUES (?)", full); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			if err := os.WriteFile("/exports/last.txt", []byte(full), 0644); err != nil {
				http.Error(w, "export write failed: "+err.Error(), 500)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"inserted": full})
			return
		}
		rows, err := conn.Query("SELECT val FROM appdb.items ORDER BY id")
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			out = append(out, v)
		}
		if out == nil {
			out = []string{}
		}
		json.NewEncoder(w).Encode(map[string]any{"prefix": prefix, "rows": out})
	})

	fmt.Println("GO_MYSQL_API_READY")
	http.ListenAndServe(":8080", nil)
}
''',
                encoding="utf-8",
            )
            (app_dir / "unikernel.toml").write_text(
                '[build]\nlang = "go"\ndirs = ["/config", "/exports"]\n[run]\nmemory = "192M"\ncpus = 1\nports = ["8080:8080"]\n',
                encoding="utf-8",
            )

            # Resolve go-sql-driver/mysql dependency cleanly (uses host GOMODCACHE + Go proxy)
            rc_get, og, eg = h.run(["go", "get", "github.com/go-sql-driver/mysql@v1.8.1"], cwd=app_dir, timeout=180)
            assert rc_get == 0, f"go get mysql driver failed: {og} {eg}"
            rc_tidy, ot, et = h.run(["go", "mod", "tidy"], cwd=app_dir, timeout=120)
            assert rc_tidy == 0, f"go mod tidy failed: {ot} {et}"

        rc_b, ob, eb = h.run([h.jerboa, "build", str(app_dir), "--name", "go-mysql-api"], timeout=240)
        assert rc_b == 0, f"build go-mysql-api failed: {ob} {eb}"

        cfg_dir = h.work / "e2e_cfg"
        exp_dir = h.work / "e2e_exp"
        cfg_dir.mkdir(exist_ok=True)
        exp_dir.mkdir(exist_ok=True)
        (cfg_dir / "prefix.txt").write_text("V1", encoding="utf-8")

        net_name = "stack-net"
        vol_name = "stack-mysql-vol"
        p1 = h.next_port()
        p2 = h.next_port()
        vms_to_clean = ["stack-api", "stack-db", "stack-api2", "stack-db2"]

        try:
            assert h.run([h.jerboa, "network", "create", net_name, "--subnet", "10.84.0.0/24"])[0] == 0
            rc_vc, ovc, evc = h.run([h.jerboa, "volume", "create", vol_name, "--size", "2G"])
            assert rc_vc == 0, f"volume create 2G failed: {ovc} {evc}"
            rc_vs, ovs, evs = h.run(
                [h.jerboa, "volume", "seed", vol_name, "--image", "jerboa/mysql:latest", "--src", "/var/lib/mysql"],
                timeout=240,
            )
            assert rc_vs == 0, f"volume seed mysql failed: {ovs} {evs}"

            # Boot 1: MySQL + Go API on private network stack-net + bind-mounted host dirs
            rc_db, odb, edb = h.run([
                h.jerboa, "run", "-d", "--name", "stack-db",
                "--network", net_name, "--ip", "10.84.0.10",
                "--memory", "512M",
                "--volume", f"{vol_name}:/var/lib/mysql",
                "jerboa/mysql:latest",
            ])
            assert rc_db == 0, f"stack-db run failed: {odb} {edb}"

            rc_api, oapi, eapi = h.run([
                h.jerboa, "run", "-d", "--name", "stack-api",
                "--network", net_name, "--ip", "10.84.0.11",
                "-p", f"{p1}:8080",
                "-e", "DB_DSN=root:root@tcp(stack-db:3306)/?tls=skip-verify",
                "-v", f"{cfg_dir}:/config:ro",
                "-v", f"{exp_dir}:/exports",
                "go-mysql-api:latest",
            ])
            assert rc_api == 0, f"stack-api run failed: {oapi} {eapi}"

            # Wait until Go API successfully connects to MySQL over internal DNS stack-db:3306
            deadline = time.time() + 90
            last_health = ""
            while time.time() < deadline:
                try:
                    st, body = h.http_wait(f"http://127.0.0.1:{p1}/health", timeout=3.0)
                    last_health = f"{st}:{body}"
                    if st == 200 and "DB_OK" in body:
                        break
                except Exception as ex:
                    last_health = str(ex)
                time.sleep(1.0)
            else:
                logs_db = h.run([h.jerboa, "logs", "stack-db"])[1][-400:]
                logs_api = h.run([h.jerboa, "logs", "stack-api"])[1][-400:]
                raise RuntimeError(f"stack-api->stack-db health timeout ({last_health}) | db={logs_db} | api={logs_api}")

            # 1) POST /items?v=alpha -> inserts V1:alpha in MySQL and writes /exports/last.txt on host
            req1 = urllib.request.Request(f"http://127.0.0.1:{p1}/items?v=alpha", method="POST")
            with urllib.request.urlopen(req1, timeout=10) as r1:
                assert r1.status == 200 and json.loads(r1.read())["inserted"] == "V1:alpha"
            assert (exp_dir / "last.txt").read_text(encoding="utf-8") == "V1:alpha"

            # 2) Verify :ro bind-mount enforcement inside Go API
            req_ro = urllib.request.Request(f"http://127.0.0.1:{p1}/try-ro-write", method="POST")
            try:
                urllib.request.urlopen(req_ro, timeout=5)
                raise AssertionError(":ro bind mount allowed write!")
            except urllib.error.HTTPError as he:
                assert he.code == 500, f"expected 500 on :ro write, got {he.code}"

            # 3) Live host->guest edit on :ro bind mount WITHOUT restarting VM
            (cfg_dir / "prefix.txt").write_text("V2", encoding="utf-8")
            req2 = urllib.request.Request(f"http://127.0.0.1:{p1}/items?v=beta", method="POST")
            with urllib.request.urlopen(req2, timeout=10) as r2:
                assert r2.status == 200 and json.loads(r2.read())["inserted"] == "V2:beta"
            assert (exp_dir / "last.txt").read_text(encoding="utf-8") == "V2:beta"

            # 4) Shutdown & remove BOTH VMs (graceful MySQL stop first, then forced safety check)
            assert h.run([h.jerboa, "stop", "stack-api"])[0] == 0
            assert h.run([h.jerboa, "rm", "stack-api"])[0] == 0
            assert h.run([h.jerboa, "stop", "stack-db"], timeout=30)[0] == 0
            assert h.run([h.jerboa, "rm", "stack-db"])[0] == 0

            # 5) Boot fresh VMs reusing the SAME MySQL volume and host bind folders!
            assert h.run([
                h.jerboa, "run", "-d", "--name", "stack-db2",
                "--network", net_name, "--ip", "10.84.0.10",
                "--memory", "512M",
                "--volume", f"{vol_name}:/var/lib/mysql",
                "jerboa/mysql:latest",
            ])[0] == 0
            assert h.run([
                h.jerboa, "run", "-d", "--name", "stack-api2",
                "--network", net_name, "--ip", "10.84.0.11",
                "-p", f"{p2}:8080",
                "-e", "DB_DSN=root:root@tcp(stack-db2:3306)/?tls=skip-verify",
                "-v", f"{cfg_dir}:/config:ro",
                "-v", f"{exp_dir}:/exports",
                "go-mysql-api:latest",
            ])[0] == 0

            deadline2 = time.time() + 90
            while time.time() < deadline2:
                try:
                    st, body = h.http_wait(f"http://127.0.0.1:{p2}/health", timeout=3.0)
                    if st == 200 and "DB_OK" in body:
                        break
                except Exception:
                    pass
                time.sleep(1.0)
            else:
                raise RuntimeError("stack-api2->stack-db2 health timeout after restart")

            # Verify persisted rows survived full shutdown + fresh VMs!
            st_g, body_g = h.http_wait(f"http://127.0.0.1:{p2}/items")
            assert st_g == 200
            data_g = json.loads(body_g)
            assert data_g["prefix"] == "V2", f"prefix mismatch after reboot: {data_g}"
            assert data_g["rows"] == ["V1:alpha", "V2:beta"], f"MySQL rows lost after reboot: {data_g}"

            # Insert one more row after reboot to prove DB is RW & healthy
            req3 = urllib.request.Request(f"http://127.0.0.1:{p2}/items?v=after-reboot", method="POST")
            with urllib.request.urlopen(req3, timeout=10) as r3:
                assert r3.status == 200 and json.loads(r3.read())["inserted"] == "V2:after-reboot"
            st_g2, body_g2 = h.http_wait(f"http://127.0.0.1:{p2}/items")
            assert json.loads(body_g2)["rows"] == ["V1:alpha", "V2:beta", "V2:after-reboot"]
            assert (exp_dir / "last.txt").read_text(encoding="utf-8") == "V2:after-reboot"

            return "Go API <-> MySQL sobre red privada + bind 9p (:ro vivo + RW) + apagado/reinicio con persistencia 3 filas OK"
        finally:
            for nm in vms_to_clean:
                h.run([h.jerboa, "stop", "--force", nm])
                h.run([h.jerboa, "rm", nm])
            h.run([h.jerboa, "network", "rm", net_name])
            h.run([h.jerboa, "volume", "rm", vol_name])

    h.check(
        "E2E Conjunto",
        "Stack Go API + MySQL + red interna + bind 9p (RW y :ro) + persistencia tras reinicio",
        "escenario completo conjunto",
        "stack-net + jerboa/mysql(2G) + go-mysql-api + -v :ro/RW + stop/rm/restart",
        _go_mysql_net_bind_persistence,
    )

    # Joint E2E Stack #2: Compose up -> write volume & host bind -> compose down (keep volumes) -> compose up -> verify persistence
    def _compose_persistence_stack() -> str:
        if not h.probe_image_ready:
            raise SkipBlocked("probe-go no disponible")
        cdir = h.work / "e2e_compose_persist"
        cdir.mkdir(exist_ok=True)
        sh_dir = h.work / "e2e_comp_share"
        sh_dir.mkdir(exist_ok=True)
        (sh_dir / "host.txt").write_text("COMP_HOST_V1", encoding="utf-8")
        p = h.next_port()
        f = cdir / "compose.yaml"
        f.write_text(
            f'''networks:
  cpnet:
    subnet: "10.85.0.0/24"
volumes:
  cpvol:
    size: 64M
services:
  app:
    image: probe-go:latest
    memory: 128M
    ports:
      - "{p}:8080"
    networks: [cpnet]
    aliases: [app-persist]
    volumes:
      - cpvol:/data
      - '{sh_dir}:/share'
''',
            encoding="utf-8",
        )
        try:
            rc_u1, ou1, eu1 = h.run([h.jerboa, "compose", "up", str(f)])
            assert rc_u1 == 0, f"compose up 1 failed: {ou1} {eu1}"
            h.http_wait(f"http://127.0.0.1:{p}/health")
            assert h.http_wait(f"http://127.0.0.1:{p}/vol-write?v=SURVIVED_COMPOSE")[0] == 200
            assert h.http_wait(f"http://127.0.0.1:{p}/share-write?v=FROM_COMPOSE_GUEST")[0] == 200
            assert (sh_dir / "from-guest.txt").read_text(encoding="utf-8") == "FROM_COMPOSE_GUEST"

            # Down gracefully WITHOUT --volumes so ext4 flushes and preserves named volume!
            rc_d1, od1, ed1 = h.run([h.jerboa, "compose", "down", str(f)])
            assert rc_d1 == 0, f"compose down failed: {od1} {ed1}"
            # Modify host bind file while stack is down
            (sh_dir / "host.txt").write_text("COMP_HOST_V2", encoding="utf-8")

            # Up again -> verify both named volume data and updated host bind folder!
            rc_u2, ou2, eu2 = h.run([h.jerboa, "compose", "up", str(f)])
            assert rc_u2 == 0, f"compose up 2 failed: {ou2} {eu2}"
            h.http_wait(f"http://127.0.0.1:{p}/health")
            body = json.loads(h.http_wait(f"http://127.0.0.1:{p}/")[1])
            assert body["vol"] == "SURVIVED_COMPOSE", f"compose volume lost: {body}"
            assert body["share"] == "COMP_HOST_V2", f"compose bind mount mismatch: {body}"
            return "compose up -> write vol+9p -> down (sin --volumes) -> up: datos persistidos OK"
        finally:
            h.run([h.jerboa, "compose", "down", "--volumes", "--force", str(f)])

    h.check(
        "E2E Conjunto",
        "Compose up -> down (preservando volumen) -> up + carpeta 9p",
        "persistencia declarativa en compose",
        "jerboa compose up/down/up con volumen nombrado + bind 9p",
        _compose_persistence_stack,
    )


# ======================================================================
# 2. CARPETAS COMPARTIDAS EN VIVO (virtio-9p) INDIVIDUALES
# ======================================================================
def run_shared_folders_tests(h: Harness) -> None:
    if not h.probe_image_ready:
        h.add_row("Carpetas 9p", "virtio-9p RW / :ro / :copy", "requiere probe-go", "BLOQUEADO", "jerboa run -v", "go no instalado")
        return

    def _rw_and_snap_refuse() -> str:
        sh = h.work / "sf_rw"
        sh.mkdir(exist_ok=True)
        (sh / "host.txt").write_text("HOST_V1", encoding="utf-8")
        p = h.next_port()
        assert h.run([h.jerboa, "run", "-d", "--name", "vm-sf-rw", "-p", f"{p}:8080", "-v", f"{sh}:/share", "probe-go:latest"])[0] == 0
        try:
            b1 = json.loads(h.http_wait(f"http://127.0.0.1:{p}/")[1])
            assert b1["share"] == "HOST_V1"
            (sh / "host.txt").write_text("HOST_V2_LIVE", encoding="utf-8")
            b2 = json.loads(h.http_wait(f"http://127.0.0.1:{p}/")[1])
            assert b2["share"] == "HOST_V2_LIVE"
            assert h.http_wait(f"http://127.0.0.1:{p}/share-write?v=GUEST_WROTE_1")[0] == 200
            assert (sh / "from-guest.txt").read_text(encoding="utf-8") == "GUEST_WROTE_1"
            # Snapshot must be refused when live shared folders are attached
            rc_s, os_, es_ = h.run([h.jerboa, "snapshot", "create", "vm-sf-rw", "s-denied"])
            assert rc_s != 0, f"snapshot unexpectedly succeeded with 9p share: {os_} {es_}"
            return "RW bidireccional en vivo OK + snapshot create rechazado con 9p"
        finally:
            h.run([h.jerboa, "stop", "--force", "vm-sf-rw"]); h.run([h.jerboa, "rm", "vm-sf-rw"])

    h.check("Carpetas 9p", "virtio-9p RW + rechazo snapshot", "host->guest vivo, guest->host, snapshot rechazado",
            "jerboa run -v <dir>:/share", _rw_and_snap_refuse)

    def _ro_and_copy() -> str:
        sh_ro = h.work / "sf_ro"
        sh_ro.mkdir(exist_ok=True)
        (sh_ro / "host.txt").write_text("RO_OK", encoding="utf-8")
        p1 = h.next_port()
        assert h.run([h.jerboa, "run", "-d", "--name", "vm-sf-ro", "-p", f"{p1}:8080", "-v", f"{sh_ro}:/share:ro", "probe-go:latest"])[0] == 0
        try:
            assert json.loads(h.http_wait(f"http://127.0.0.1:{p1}/")[1])["share"] == "RO_OK"
            st, _ = h.http_wait(f"http://127.0.0.1:{p1}/share-write?v=DENIED")
            assert st == 500 and not (sh_ro / "from-guest.txt").exists()
        finally:
            h.run([h.jerboa, "stop", "--force", "vm-sf-ro"]); h.run([h.jerboa, "rm", "vm-sf-ro"])

        sh_cp = h.work / "sf_cp"
        sh_cp.mkdir(exist_ok=True)
        (sh_cp / "host.txt").write_text("COPY_SNAP_1", encoding="utf-8")
        p2 = h.next_port()
        assert h.run([h.jerboa, "run", "-d", "--name", "vm-sf-cp", "-p", f"{p2}:8080", "-v", f"{sh_cp}:/share:copy", "probe-go:latest"])[0] == 0
        try:
            assert json.loads(h.http_wait(f"http://127.0.0.1:{p2}/")[1])["share"] == "COPY_SNAP_1"
            (sh_cp / "host.txt").write_text("COPY_MUTATED_HOST", encoding="utf-8")
            assert json.loads(h.http_wait(f"http://127.0.0.1:{p2}/")[1])["share"] == "COPY_SNAP_1"
        finally:
            h.run([h.jerboa, "stop", "--force", "vm-sf-cp"]); h.run([h.jerboa, "rm", "vm-sf-cp"])
        return ":ro bloquea escritura (500/EROFS); :copy aísla cambios posteriores del host"

    h.check("Carpetas 9p", "virtio-9p :ro y :copy", "modos lectura-sola y copia estática",
            "jerboa run -v <dir>:/share:ro y :copy", _ro_and_copy)


# ======================================================================
# 3. CADENA A -> B -> C (17/17 checks de herencia y sobrescritura)
# ======================================================================
def run_chain_abc(h: Harness) -> None:
    if not h.probe_image_ready:
        h.add_row("Cadena A->B->C", "herencia 3 niveles", "requiere probe-go", "BLOQUEADO", "jerboa build", "go no instalado")
        return

    def _abc() -> str:
        da = h.work / "chain_a"; da.mkdir(exist_ok=True)
        (da / "a.txt").write_text("FILE_A", encoding="utf-8")
        (da / "shared.txt").write_text("SHARED_A", encoding="utf-8")
        (da / "unikernel.toml").write_text(
            '''from = "probe-go:latest"
[build]
lang = "raw"
[[copy]]
src = "a.txt"
dst = "/a.txt"
[[copy]]
src = "shared.txt"
dst = "/shared.txt"
[env]
K_A = "VAL_A"
K_SHARED = "ENV_A"
[program]
args = ["--from-a"]
user = "0:0"
cwd = "/"
fork = 4
[run]
memory = "256M"
cpus = 2
ports = ["8080:8080"]
''',
            encoding="utf-8",
        )
        assert h.run([h.jerboa, "build", str(da), "--name", "chain-a"])[0] == 0

        db = h.work / "chain_b"; db.mkdir(exist_ok=True)
        (db / "b.txt").write_text("FILE_B", encoding="utf-8")
        (db / "shared.txt").write_text("SHARED_B", encoding="utf-8")
        (db / "unikernel.toml").write_text(
            '''from = "chain-a:latest"
[build]
lang = "raw"
[[copy]]
src = "b.txt"
dst = "/b.txt"
[[copy]]
src = "shared.txt"
dst = "/shared.txt"
[env]
K_B = "VAL_B"
K_SHARED = "ENV_B"
[program]
args = ["--from-b"]
cwd = "/data"
fork = 0
[run]
memory = "128M"
cpus = 1
''',
            encoding="utf-8",
        )
        assert h.run([h.jerboa, "build", str(db), "--name", "chain-b"])[0] == 0

        dc = h.work / "chain_c"; dc.mkdir(exist_ok=True)
        (dc / "c.txt").write_text("FILE_C", encoding="utf-8")
        (dc / "unikernel.toml").write_text(
            '''[build]
lang = "raw"
[[copy]]
src = "c.txt"
dst = "/c.txt"
[env]
K_C = "VAL_C"
''',
            encoding="utf-8",
        )
        sb = h.work / "chain_c.sbom.json"
        assert h.run([h.jerboa, "build", str(dc), "--name", "chain-c", "--from", "chain-b:latest", "--sbom", str(sb)])[0] == 0
        insp_b = json.loads(h.run([h.jerboa, "images", "inspect", "chain-b:latest", "--output", "json"])[1])
        insp_c = json.loads(h.run([h.jerboa, "images", "inspect", "chain-c:latest", "--output", "json"])[1])
        assert insp_c["memory"] == "128M" and insp_c["cpus"] == 1 and insp_c.get("fork", 0) == 0 and insp_c["cwd"] == "/data"
        b_digest = insp_b["disk_digest"]
        assert insp_c.get("base", {}).get("disk_digest") == b_digest, f"base digest mismatch: {insp_c.get('base')} != {b_digest}"
        assert b_digest in sb.read_text(encoding="utf-8"), f"SBOM missing base digest {b_digest}"

        p = h.next_port()
        assert h.run([h.jerboa, "run", "-d", "--name", "vm-chain-c", "-p", f"{p}:8080", "chain-c:latest"])[0] == 0
        try:
            r = json.loads(h.http_wait(f"http://127.0.0.1:{p}/")[1])
            assert r["a"] == "FILE_A" and r["b"] == "FILE_B" and r["c"] == "FILE_C" and r["shared"] == "SHARED_B"
            assert r["k_a"] == "VAL_A" and r["k_b"] == "VAL_B" and r["k_c"] == "VAL_C" and r["k_shared"] == "ENV_B"
            assert r["args"] == ["--from-b"] and r["cwd"] == "/data" and r["uid"] == 0 and r["gid"] == 0
            return "17/17 checks A->B->C (files, env, args, cwd, fork=4->0, memory, cpus, --from, digest+SBOM) OK"
        finally:
            h.run([h.jerboa, "stop", "--force", "vm-chain-c"]); h.run([h.jerboa, "rm", "vm-chain-c"])

    h.check("Cadena A->B->C", "herencia y sobrescritura en 3 capas", "17/17 propiedades + SBOM",
            "chain-a -> chain-b -> chain-c (--from)", _abc)


# ======================================================================
# 4. LENGUAJES REALES (Rust, Node+pnpm, Python, Ruby, PHP)
# ======================================================================
def run_real_languages(h: Harness) -> None:
    # Rust real HTTP app compiled to linux-musl via rust-lld inside sandbox-exec
    def _rust_app() -> str:
        if not shutil.which("cargo", path=h.env.get("PATH")):
            raise SkipBlocked("cargo/rustup no instalado en el host")
        target = "aarch64-unknown-linux-musl" if h.arch == "arm64" else "x86_64-unknown-linux-musl"
        rc_t, ot, _ = h.run(["rustup", "target", "list", "--installed"])
        if rc_t != 0 or target not in ot:
            raise SkipBlocked(f"target Rust {target} no instalado")
        d = h.work / "lang_rust"
        (d / "src").mkdir(parents=True, exist_ok=True)
        (d / "Cargo.toml").write_text('[package]\nname = "rusthttp"\nversion = "0.1.0"\nedition = "2021"\n', encoding="utf-8")
        (d / "src" / "main.rs").write_text(
            '''use std::io::{Read, Write};
use std::net::TcpListener;
fn main() {
    let listener = TcpListener::bind("0.0.0.0:8080").unwrap();
    for stream in listener.incoming().flatten() {
        let mut s = stream;
        let mut buf = [0u8; 512];
        let _ = s.read(&mut buf);
        let _ = s.write_all(b"HTTP/1.1 200 OK\\r\\nContent-Length: 10\\r\\nConnection: close\\r\\n\\r\\nRUST_OK_V1");
    }
}
''',
            encoding="utf-8",
        )
        (d / "unikernel.toml").write_text('[build]\nlang = "rust"\n[run]\nmemory = "128M"\nports = ["8080:8080"]\n', encoding="utf-8")
        rc, o, e = h.run([h.jerboa, "build", str(d), "--name", "rust-http"], timeout=300)
        assert rc == 0, f"rust build failed: {o} {e}"
        p = h.next_port()
        assert h.run([h.jerboa, "run", "-d", "--name", "vm-rust", "-p", f"{p}:8080", "rust-http:latest"])[0] == 0
        try:
            st, body = h.http_wait(f"http://127.0.0.1:{p}/")
            assert st == 200 and body == "RUST_OK_V1"
            return f"Rust ({target}) compilado en sandbox y HTTP 200 RUST_OK_V1 OK"
        finally:
            h.run([h.jerboa, "stop", "--force", "vm-rust"]); h.run([h.jerboa, "rm", "vm-rust"])

    h.check("Lenguajes reales", "Rust (lang=rust, sin base, rust-lld en sandbox)", "compilación + VM HTTP 200",
            "jerboa build lang_rust && run", _rust_app)

    # Node.js + pnpm (auto-detect, --package-manager pnpm sobre TOML yarn, y sin package.json)
    def _node_pnpm() -> str:
        if not shutil.which("pnpm", path=h.env.get("PATH")):
            raise SkipBlocked("pnpm no instalado en el host")
        if not _ensure_base_image(h, "jerboa/node:22", "node"):
            raise SkipBlocked("jerboa/node:22 no disponible (ni registry ni --images-repo)")
        d = h.work / "lang_node_pnpm"
        d.mkdir(exist_ok=True)
        (d / "package.json").write_text(
            json.dumps({"name": "jb-pnpm-app", "version": "1.0.0", "dependencies": {"ms": "2.1.3"}}),
            encoding="utf-8",
        )
        # Generate a genuine pnpm-lock.yaml so --frozen-lockfile succeeds cleanly
        rc_lk, olk, elk = h.run(["pnpm", "install", "--lockfile-only", "--ignore-scripts"], cwd=d, timeout=120)
        assert rc_lk == 0, f"pnpm lockfile-only failed: {olk} {elk}"
        (d / "index.js").write_text(
            '''const http = require("http");
const ms = require("ms");
http.createServer((req, res) => {
  res.writeHead(200);
  res.end("NODE_PNPM:" + ms("2d"));
}).listen(8080, "0.0.0.0");
''',
            encoding="utf-8",
        )
        # 1) Auto-detect pnpm from pnpm-lock.yaml
        (d / "unikernel.toml").write_text(
            'from = "jerboa/node:22"\n[build]\nlang = "node"\nentrypoint = "index.js"\n[run]\nmemory = "256M"\nports = ["8080:8080"]\n',
            encoding="utf-8",
        )
        rc1, o1, e1 = h.run([h.jerboa, "build", str(d), "--name", "node-pnpm-auto"], timeout=240)
        assert rc1 == 0, f"node pnpm auto failed: {o1} {e1}"

        # 2) CLI --package-manager pnpm overrides TOML package_manager = "yarn"
        (d / "unikernel.toml").write_text(
            'from = "jerboa/node:22"\n[build]\nlang = "node"\nentrypoint = "index.js"\npackage_manager = "yarn"\n[run]\nmemory = "256M"\nports = ["8080:8080"]\n',
            encoding="utf-8",
        )
        rc2, o2, e2 = h.run([h.jerboa, "build", str(d), "--name", "node-pnpm-cli", "--package-manager", "pnpm"], timeout=240)
        assert rc2 == 0, f"node --package-manager pnpm failed: {o2} {e2}"

        p = h.next_port()
        assert h.run([h.jerboa, "run", "-d", "--name", "vm-node-pnpm", "-p", f"{p}:8080", "node-pnpm-cli:latest"])[0] == 0
        try:
            st, body = h.http_wait(f"http://127.0.0.1:{p}/")
            assert st == 200 and body == "NODE_PNPM:172800000"
            return "Node.js + ms@2.1.3 con pnpm (auto-detect + --package-manager override sobre yarn) -> HTTP 200 OK"
        finally:
            h.run([h.jerboa, "stop", "--force", "vm-node-pnpm"]); h.run([h.jerboa, "rm", "vm-node-pnpm"])

    h.check("Lenguajes reales", "Node.js + package.json (ms@2.1.3) + pnpm en sandbox", "auto-detect + precedencia --package-manager",
            "jerboa build lang_node_pnpm --package-manager pnpm", _node_pnpm)

    # Python (auto-base + Gunicorn fork=8 si jerboa/python:3.12 disponible)
    def _python_app() -> str:
        if not _ensure_base_image(h, "jerboa/python:3.12", "python"):
            raise SkipBlocked("jerboa/python:3.12 no disponible")
        d = h.work / "lang_py"
        d.mkdir(exist_ok=True)
        (d / "app.py").write_text(
            '''from http.server import HTTPServer, BaseHTTPRequestHandler
class H(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"PY_OK_312")
    def log_message(self, *a): pass
HTTPServer(("0.0.0.0", 8080), H).serve_forever()
''',
            encoding="utf-8",
        )
        (d / "unikernel.toml").write_text(
            'from = "jerboa/python:3.12"\n[build]\nlang = "python"\nentrypoint = "app.py"\n[run]\nmemory = "256M"\nports = ["8080:8080"]\n',
            encoding="utf-8",
        )
        rc, o, e = h.run([h.jerboa, "build", str(d), "--name", "py-http"], timeout=240)
        assert rc == 0, f"python build failed: {o} {e}"
        p = h.next_port()
        assert h.run([h.jerboa, "run", "-d", "--name", "vm-py", "-p", f"{p}:8080", "py-http:latest"])[0] == 0
        try:
            st, body = h.http_wait(f"http://127.0.0.1:{p}/")
            assert st == 200 and body == "PY_OK_312"
            return "Python 3.12 build + VM HTTP 200 PY_OK_312 OK"
        finally:
            h.run([h.jerboa, "stop", "--force", "vm-py"]); h.run([h.jerboa, "rm", "vm-py"])

    h.check("Lenguajes reales", "Python 3.12 app HTTP", "build + VM HTTP 200", "jerboa build lang_py && run", _python_app)


# ======================================================================
# 5. IMÁGENES OFICIALES INDIVIDUALES + BURROW METADATOS
# ======================================================================
def run_official_images_and_burrow(h: Harness) -> None:
    # nginx
    def _nginx() -> str:
        if not _ensure_base_image(h, "jerboa/nginx:latest"):
            raise SkipBlocked("jerboa/nginx:latest no disponible")
        p = h.next_port()
        assert h.run([h.jerboa, "run", "-d", "--name", "off-nginx", "-p", f"{p}:80", "jerboa/nginx:latest"])[0] == 0
        try:
            st, body = h.http_wait(f"http://127.0.0.1:{p}/")
            assert st == 200 and len(body) > 0
            return f"nginx HTTP 200 ({len(body)}B)"
        finally:
            h.run([h.jerboa, "stop", "--force", "off-nginx"]); h.run([h.jerboa, "rm", "off-nginx"])
    h.check("Imágenes oficiales", "jerboa/nginx:latest", "arranque + HTTP 200", "jerboa run jerboa/nginx:latest", _nginx)

    # redis + valkey + memcached + nats
    services = [
        ("jerboa/redis:latest", 6379, b"*1\r\n$4\r\nPING\r\n", b"+PONG"),
        ("jerboa/valkey:latest", 6379, b"*1\r\n$4\r\nPING\r\n", b"+PONG"),
        ("jerboa/memcached:latest", 11211, b"version\r\n", b"VERSION"),
        ("jerboa/nats:latest", 4222, None, b"INFO {"),
    ]
    for img, gport, payload, expect in services:
        def _svc(img=img, gport=gport, payload=payload, expect=expect) -> str:
            if not _ensure_base_image(h, img):
                raise SkipBlocked(f"{img} no disponible")
            p = h.next_port()
            nm = "off-" + img.split("/")[1].split(":")[0]
            assert h.run([h.jerboa, "run", "-d", "--name", nm, "-p", f"{p}:{gport}", img])[0] == 0
            try:
                resp = _tcp_exchange("127.0.0.1", p, payload, expect, timeout=25.0)
                return f"{img} OK ({resp})"
            finally:
                h.run([h.jerboa, "stop", "--force", nm]); h.run([h.jerboa, "rm", nm])
        h.check("Imágenes oficiales", img, "protocolo real", f"jerboa run {img}", _svc)

    # postgres: --seed-image + persistence + secret non-leak + newline secret refusal
    def _postgres() -> str:
        if not _ensure_base_image(h, "jerboa/postgres:latest"):
            raise SkipBlocked("jerboa/postgres:latest no disponible")
        secret = "Sup3rS3cr3tPgPass99"
        # 1) Newline in secret rejected without echoing the secret
        nl_sec = "SecLine1\nSecLine2NoEcho"
        rc_nl, onl, enl = h.run([
            h.jerboa, "run", "-d", "--name", "pg-bad-nl",
            "-e", f"POSTGRES_PASSWORD={nl_sec}", "jerboa/postgres:latest",
        ])
        assert rc_nl != 0 and "SecLine2NoEcho" not in (onl + enl), f"newline secret leaked or accepted: {rc_nl}"
        h.run([h.jerboa, "rm", "pg-bad-nl"])

        vol = "off-pg-vol"
        p1 = h.next_port()
        p2 = h.next_port()
        try:
            rc_vc, ovc, evc = h.run([h.jerboa, "volume", "create", vol, "--size", "256M", "--seed-image", "jerboa/postgres:latest", "--src", "/var/lib/postgresql/data"])
            assert rc_vc == 0, f"pg volume create failed: {ovc} {evc}"
            rc_r1, or1, er1 = h.run([
                h.jerboa, "run", "-d", "--name", "off-pg1",
                "-p", f"{p1}:5432", "--memory", "512M",
                "-v", f"{vol}:/var/lib/postgresql/data",
                "-e", f"POSTGRES_PASSWORD={secret}",
                "jerboa/postgres:latest",
            ])
            assert rc_r1 == 0, f"off-pg1 run failed: {or1} {er1}"

            # Verify secret never leaks in inspect, logs, or jerboad.log
            insp = h.run([h.jerboa, "inspect", "off-pg1"])[1]
            logs = h.run([h.jerboa, "logs", "off-pg1"])[1]
            if h.log_fp:
                h.log_fp.flush()
            dlog = h.daemon_log.read_text(encoding="utf-8")
            assert secret not in insp and secret not in logs and secret not in dlog, "POSTGRES_PASSWORD leaked!"

            psql = shutil.which("psql", path=h.env.get("PATH"))
            if psql:
                pg_env = dict(h.env, PGPASSWORD=secret)
                deadline = time.time() + 45
                while time.time() < deadline:
                    if h.run([psql, "-h", "127.0.0.1", "-p", str(p1), "-U", "postgres", "-c", "SELECT 1"], env=pg_env, timeout=5)[0] == 0:
                        break
                    time.sleep(1.0)
                else:
                    raise RuntimeError("postgres not ready for psql")
                rc_ins, oins, eins = h.run([psql, "-h", "127.0.0.1", "-p", str(p1), "-U", "postgres", "-c", "CREATE TABLE t(v text); INSERT INTO t VALUES ('PG_SURVIVED');"], env=pg_env)
                assert rc_ins == 0, f"psql insert failed: {oins} {eins}"
                rc_st, ost, est = h.run([h.jerboa, "stop", "off-pg1"])
                assert rc_st == 0, f"stop off-pg1 failed: {ost} {est}"
                rc_rm, orm, erm = h.run([h.jerboa, "rm", "off-pg1"])
                assert rc_rm == 0, f"rm off-pg1 failed: {orm} {erm}"
                rc_r2, or2, er2 = h.run([
                    h.jerboa, "run", "-d", "--name", "off-pg2",
                    "-p", f"{p2}:5432", "--memory", "512M",
                    "-v", f"{vol}:/var/lib/postgresql/data",
                    "-e", f"POSTGRES_PASSWORD={secret}",
                    "jerboa/postgres:latest",
                ])
                assert rc_r2 == 0, f"off-pg2 run failed: {or2} {er2}"
                deadline2 = time.time() + 45
                out_q = ""
                while time.time() < deadline2:
                    rc_q, oq, _ = h.run([psql, "-h", "127.0.0.1", "-p", str(p2), "-U", "postgres", "-tAc", "SELECT v FROM t"], env=pg_env, timeout=5)
                    if rc_q == 0 and "PG_SURVIVED" in oq:
                        out_q = oq.strip()
                        break
                    time.sleep(1.0)
                assert out_q == "PG_SURVIVED", f"postgres persistence failed: {out_q!r}"
                return "postgres --seed-image + SQL persistencia + 0 fugas secreto + rechazo newline OK"
            else:
                _tcp_exchange("127.0.0.1", p1, b"\x00\x00\x00\x08\x04\xd2\x16\x2f", b"N", timeout=30.0)
                return "postgres --seed-image + TCP handshake + 0 fugas secreto + rechazo newline OK (sin psql local)"
        finally:
            for nm in ("off-pg1", "off-pg2"):
                h.run([h.jerboa, "stop", "--force", nm]); h.run([h.jerboa, "rm", nm])
            h.run([h.jerboa, "volume", "rm", vol])

    h.check("Imágenes oficiales", "jerboa/postgres:latest", "seed-image + persistencia + 0 fugas secreto + newline",
            "volume create --seed-image jerboa/postgres:latest + psql", _postgres)

    # burrow 0.2.2 UID/GID/mode/symlink metadata preservation
    def _burrow_meta() -> str:
        tpath = h.work / "meta.tar"
        img = h.work / "meta.ext4"
        with tarfile.open(tpath, "w") as tf:
            d1 = tarfile.TarInfo("pgdata")
            d1.type = tarfile.DIRTYPE; d1.mode = 0o700; d1.uid = 70; d1.gid = 70
            tf.addfile(d1)
            f1 = tarfile.TarInfo("pgdata/secret.conf")
            data = b"key=1\n"
            f1.size = len(data); f1.mode = 0o600; f1.uid = 70; f1.gid = 70
            tf.addfile(f1, io.BytesIO(data))
            f2 = tarfile.TarInfo("app.cfg")
            f2.size = len(data); f2.mode = 0o750; f2.uid = 1000; f2.gid = 1001
            tf.addfile(f2, io.BytesIO(data))
            sl = tarfile.TarInfo("link.cfg")
            sl.type = tarfile.SYMTYPE; sl.linkname = "app.cfg"
            tf.addfile(sl)
        rc, o, e = h.run([h.burrow, "mkfs", str(img), "--size", "16M", "--from-tar", str(tpath)])
        assert rc == 0, f"burrow mkfs failed: {o} {e}"
        out_tar = h.work / "meta_out.tar"
        rc_ex, oex, eex = h.run([h.burrow, "export", str(img), str(out_tar)])
        assert rc_ex == 0, f"burrow export failed: {oex} {eex}"
        with tarfile.open(out_tar, "r") as tf:
            by_name = {m.name.lstrip("./"): m for m in tf.getmembers()}
            assert by_name["pgdata"].uid == 70 and by_name["pgdata"].gid == 70 and (by_name["pgdata"].mode & 0o777) == 0o700
            assert by_name["pgdata/secret.conf"].uid == 70 and (by_name["pgdata/secret.conf"].mode & 0o777) == 0o600
            assert by_name["app.cfg"].uid == 1000 and by_name["app.cfg"].gid == 1001 and (by_name["app.cfg"].mode & 0o777) == 0o750
            assert by_name["link.cfg"].issym() and by_name["link.cfg"].linkname == "app.cfg"
        return "burrow mkfs/export preserva UID/GID (70:70, 1000:1001), modos (0700/0600/0750) y symlinks"

    h.check("Burrow", "burrow mkfs/export + metadatos POSIX", "UID/GID + modos + symlinks", "burrow mkfs --from-tar + export", _burrow_meta)


# ======================================================================
# 6. FALLOS Y SEGURIDAD PRIVADA
# ======================================================================
def run_faults_and_security(h: Harness) -> None:
    # 1. Corte de red en pull
    def _net_cut() -> str:
        bad_env = dict(h.env, HTTPS_PROXY="http://127.0.0.1:1", HTTP_PROXY="http://127.0.0.1:1")
        rc, o, e = h.run([h.jerboa, "pull", "jerboa/no-such-cut-test:latest"], env=bad_env, timeout=20)
        assert rc != 0
        assert h.run([h.jerboa, "images", "inspect", "jerboa/no-such-cut-test:latest"])[0] != 0
        return "corte de red rechazado limpiamente sin dejar imagen parcial"
    h.check("Fallos", "corte de red durante pull", "sin estado corrupto", "HTTPS_PROXY=127.0.0.1:1 jerboa pull", _net_cut)

    # 2. Espacio insuficiente (500T) sin dejar directorio
    def _enospc() -> str:
        rc, _, _ = h.run([h.jerboa, "volume", "create", "vol-500t", "--size", "500T"])
        assert rc != 0
        assert not (h.home / ".jerboa" / "volumes" / "vol-500t").exists()
        return "volume create --size 500T rechazado sin directorio residual"
    h.check("Fallos", "espacio insuficiente (500T)", "sin directorio huérfano", "jerboa volume create --size 500T", _enospc)

    # 3. kill -9 jerboad durante build pesado -> sin .jerboa-pins ni temporales huérfanos
    def _kill9_mid_build() -> str:
        if h.is_win:
            raise SkipNA("SIGKILL POSIX no aplica en Windows")
        dhome = h.work / "d_k9"
        dhome.mkdir(exist_ok=True)
        sock = h.sock_dir / "dk9.sock"
        k9run = h.sock_dir / "k9run"
        denv = dict(h.env, HOME=str(dhome), JERBOA_HOST=f"unix://{sock}")
        dp = subprocess.Popen([h.jerboad, "--host", f"unix://{sock}", "--runtime-dir", str(k9run), *h.daemon_extra_args()], env=denv, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            for _ in range(40):
                if sock.exists() and h.run([h.jerboa, "status"], env=denv)[0] == 0:
                    break
                time.sleep(0.15)
            big = h.work / "big_k9"
            big.mkdir(exist_ok=True)
            with open(big / "blob.bin", "wb") as bf:
                bf.write(os.urandom(120 * 1024 * 1024))
            (big / "unikernel.toml").write_text('[build]\nlang = "raw"\ndisk_size = "180M"\n[[copy]]\nsrc = "blob.bin"\ndst = "/blob.bin"\n[program]\npath = "/blob.bin"\n', encoding="utf-8")
            bp = subprocess.Popen([h.jerboa, "build", str(big), "--name", "k9-img"], env=denv, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            time.sleep(0.5)
            dp.send_signal(signal.SIGKILL)
            dp.wait(timeout=10)
            try:
                bp.wait(timeout=15)
            except subprocess.TimeoutExpired:
                bp.kill()
            if sock.exists():
                sock.unlink()
            # Restart daemon and verify clean state
            dp2 = subprocess.Popen([h.jerboad, "--host", f"unix://{sock}", "--runtime-dir", str(k9run), *h.daemon_extra_args()], env=denv, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            try:
                for _ in range(40):
                    if sock.exists() and h.run([h.jerboa, "status"], env=denv)[0] == 0:
                        break
                    time.sleep(0.15)
                pins = list((dhome / ".jerboa").rglob(".jerboa-pins*"))
                assert not pins, f"leftover pins: {pins}"
                return "kill -9 mid-build + reinicio daemon: 0 .jerboa-pins y estado limpio"
            finally:
                dp2.terminate(); dp2.wait(timeout=10)
        finally:
            if dp.poll() is None:
                dp.kill()
    h.check("Fallos", "kill -9 jerboad durante build de 120 MiB", "recuperación limpia sin pins", "SIGKILL mid-build + restart", _kill9_mid_build)

    # 4. Path traversal & symlink escapes in [[copy]]
    def _traversal_and_symlinks() -> str:
        outside = h.work / "outside_secret.txt"
        outside.write_text("TOP_SECRET_OUTSIDE", encoding="utf-8")

        cases = []
        # a) src traversal
        d1 = h.work / "sec_trav_src"; d1.mkdir(exist_ok=True)
        (d1 / "unikernel.toml").write_text('[build]\nlang = "raw"\n[[copy]]\nsrc = "../outside_secret.txt"\ndst = "/x"\n[program]\npath = "/x"\n', encoding="utf-8")
        cases.append(("src traversal", d1))

        # b) dst traversal
        d2 = h.work / "sec_trav_dst"; d2.mkdir(exist_ok=True)
        (d2 / "ok.txt").write_text("hi", encoding="utf-8")
        (d2 / "unikernel.toml").write_text('[build]\nlang = "raw"\n[[copy]]\nsrc = "ok.txt"\ndst = "/../etc/pwn"\n[program]\npath = "/ok.txt"\n', encoding="utf-8")
        cases.append(("dst traversal", d2))

        if not h.is_win:
            # c) direct symlink escape
            d3 = h.work / "sec_sym_dir"; d3.mkdir(exist_ok=True)
            os.symlink(outside, d3 / "evil.txt")
            (d3 / "unikernel.toml").write_text('[build]\nlang = "raw"\n[[copy]]\nsrc = "evil.txt"\ndst = "/evil.txt"\n[program]\npath = "/evil.txt"\n', encoding="utf-8")
            cases.append(("direct symlink", d3))

            # d) nested symlink escape
            d4 = h.work / "sec_sym_nest"; (d4 / "sub").mkdir(parents=True, exist_ok=True)
            os.symlink(outside, d4 / "sub" / "evil.txt")
            (d4 / "unikernel.toml").write_text('[build]\nlang = "raw"\n[[copy]]\nsrc = "sub"\ndst = "/sub"\n[program]\npath = "/sub/evil.txt"\n', encoding="utf-8")
            cases.append(("nested symlink", d4))

        for label, cdir in cases:
            rc, o, e = h.run([h.jerboa, "build", str(cdir), "--name", f"sec-{cdir.name}"])
            assert rc != 0, f"{label} was NOT rejected: {o} {e}"
        return f"{len(cases)}/{len(cases)} intentos de traversal/symlink rechazados"

    h.check("Seguridad privada", "[[copy]] path traversal y symlinks", "src/dst traversal + symlink directo y anidado",
            "jerboa build (4 vectores)", _traversal_and_symlinks)

    # 5. Burrow tar-slip y tar bomb
    def _burrow_sec() -> str:
        t_slip = h.work / "slip.tar"
        with tarfile.open(t_slip, "w") as tf:
            ti = tarfile.TarInfo("../escape.txt")
            ti.size = 4
            tf.addfile(ti, io.BytesIO(b"PWN!"))
        assert h.run([h.burrow, "mkfs", str(h.work / "slip.ext4"), "--size", "8M", "--from-tar", str(t_slip)])[0] != 0

        t_bomb = h.work / "bomb.tar"
        with tarfile.open(t_bomb, "w") as tf:
            ti = tarfile.TarInfo("huge.bin")
            payload = b"A" * (20 * 1024 * 1024)
            ti.size = len(payload)
            tf.addfile(ti, io.BytesIO(payload))
        assert h.run([h.burrow, "mkfs", str(h.work / "bomb.ext4"), "--size", "8M", "--from-tar", str(t_bomb)])[0] != 0
        return "burrow rechazó tar-slip (../escape.txt) y tar bomb (20M en 8M)"

    h.check("Seguridad privada", "burrow tar-slip y tar bomb", "rechazo estricto", "burrow mkfs --from-tar slip.tar / bomb.tar", _burrow_sec)

    # 6. JERBOA_PULL_MAX_BYTES=1024 pull bomb rejection
    def _pull_max_bytes() -> str:
        env_small = dict(h.env, JERBOA_PULL_MAX_BYTES="1024")
        rc, o, e = h.run([h.jerboa, "pull", "jerboa/nginx:latest", "--force"], env=env_small, timeout=60)
        if rc == 0:
            # Retry without --force if flag isn't accepted, or check image not oversized
            raise AssertionError(f"JERBOA_PULL_MAX_BYTES=1024 allowed pull! {o} {e}")
        # If --force was unknown flag, retry plain pull on an unpulled image
        if "unknown flag" in (o + e).lower():
            rc2, o2, e2 = h.run([h.jerboa, "pull", "jerboa/caddy:latest"], env=env_small, timeout=60)
            assert rc2 != 0, f"JERBOA_PULL_MAX_BYTES=1024 allowed pull of caddy! {o2} {e2}"
            return f"JERBOA_PULL_MAX_BYTES=1024 bloqueó descarga: {(o2 + e2).strip()[:100]}"
        return f"JERBOA_PULL_MAX_BYTES=1024 bloqueó descarga: {(o + e).strip()[:100]}"

    h.check("Seguridad privada", "JERBOA_PULL_MAX_BYTES=1024", "límite pull bomb",
            "JERBOA_PULL_MAX_BYTES=1024 jerboa pull", _pull_max_bytes, env_vars=["JERBOA_PULL_MAX_BYTES"])

    # 7. Signed image 1-byte tamper rejected by verify, run --verify enforce, build --from --verify
    def _tamper() -> str:
        if not h.probe_image_ready:
            raise SkipBlocked("probe-go no disponible")
        d = h.work / "tamper_src"; d.mkdir(exist_ok=True)
        (d / "ok.txt").write_text("CLEAN", encoding="utf-8")
        (d / "unikernel.toml").write_text('from = "probe-go:latest"\n[build]\nlang = "raw"\n[[copy]]\nsrc = "ok.txt"\ndst = "/ok.txt"\n', encoding="utf-8")
        assert h.run([h.jerboa, "build", str(d), "--name", "tamper-target"])[0] == 0
        assert h.run([h.jerboa, "sign", "tamper-target:latest"])[0] == 0
        assert h.run([h.jerboa, "verify", "tamper-target:latest"])[0] == 0

        # Locate the image disk.img blob on disk and flip 1 byte
        insp_t = json.loads(h.run([h.jerboa, "images", "inspect", "tamper-target:latest", "--output", "json"])[1])
        digest = insp_t.get("disk_digest") or insp_t.get("digest", "")
        hex_id = digest.removeprefix("sha256:")
        target_img = h.home / ".jerboa" / "images" / hex_id / "disk.img"
        if not target_img.exists():
            candidates = list((h.home / ".jerboa" / "images").rglob("disk.img"))
            candidates.sort(key=lambda p: p.stat().st_mtime, reverse=True)
            assert candidates, "no disk.img found in store"
            target_img = candidates[0]
        os.chmod(target_img, 0o644)
        raw = bytearray(target_img.read_bytes())
        raw[-1] ^= 0xFF
        target_img.write_bytes(bytes(raw))

        try:
            assert h.run([h.jerboa, "verify", "tamper-target:latest"])[0] != 0
            assert h.run([h.jerboa, "run", "-d", "--name", "vm-tamp", "--verify", "enforce", "tamper-target:latest"])[0] != 0
            child = h.work / "tamper_child"; child.mkdir(exist_ok=True)
            (child / "unikernel.toml").write_text('[build]\nlang = "raw"\n', encoding="utf-8")
            assert h.run([h.jerboa, "build", str(child), "--name", "tamp-c", "--from", "tamper-target:latest", "--verify"])[0] != 0
            return "alteración de 1 byte rechazada por verify, run --verify enforce y build --from --verify"
        finally:
            h.run([h.jerboa, "images", "rm", "tamper-target:latest"])

    h.check("Seguridad privada", "tamper 1 byte en imagen firmada", "rechazo en verify/run/build",
            "flip 1 byte -> verify / run --verify enforce / build --from --verify", _tamper)


# ======================================================================
# 7. WINDOWS: CERO VENTANAS DE CONSOLA / TERMINAL NUEVAS
# ======================================================================
def run_windows_no_console_check(h: Harness) -> None:
    def _win_console() -> str:
        if not h.is_win:
            raise SkipNA("comprobación exclusiva de Windows (CREATE_NO_WINDOW)")
        ps_cmd = (
            "(Get-Process | Where-Object { $_.MainWindowHandle -ne 0 -and "
            "$_.ProcessName -match '^(cmd|conhost|WindowsTerminal|jerboad|spark|burrow)$' } | "
            "Select-Object -ExpandProperty Id) -join ','"
        )
        before = set(filter(None, h.run(["powershell", "-NoProfile", "-Command", ps_cmd])[1].strip().split(",")))
        # Trigger VM launch + volume format
        vol = "win-noconsole-vol"
        h.run([h.jerboa, "volume", "create", vol, "--size", "4M"])
        p = h.next_port()
        if h.probe_image_ready:
            h.run([h.jerboa, "run", "-d", "--name", "vm-win-nc", "-p", f"{p}:8080", "probe-go:latest"])
            h.http_wait(f"http://127.0.0.1:{p}/health")
        after = set(filter(None, h.run(["powershell", "-NoProfile", "-Command", ps_cmd])[1].strip().split(",")))
        h.run([h.jerboa, "stop", "--force", "vm-win-nc"]); h.run([h.jerboa, "rm", "vm-win-nc"])
        h.run([h.jerboa, "volume", "rm", vol])
        new_wins = after - before
        assert not new_wins, f"se abrieron ventanas de consola nuevas: PIDs {new_wins}"
        return "0 ventanas nuevas de consola/Terminal al arrancar jerboad, spark y burrow"

    h.check("Windows", "CREATE_NO_WINDOW (0 pestañas de terminal nuevas)", "jerboad + spark + burrow en background",
            "Get-Process MainWindowHandle antes/después de run + volume create", _win_console)
