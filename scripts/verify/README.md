# Suite de verificación 100% exhaustiva de Jerboa (`scripts/verify/`)

Suite modular, aislada y autodirigida por **6 Coverage Gates automáticos al 100%** para validar candidatos de publicación de Jerboa sobre los binarios reales en macOS, Linux y Windows.

## Arquitectura modular

| Módulo | Responsabilidad |
|---|---|
| `full-suite.py` | Orquestador CLI, ejecución de los 6 Coverage Gates y emisión de `MATRIX.md` + `summary.json`. |
| `harness.py` | Aislamiento completo (`HOME`/`USERPROFILE`, `TMPDIR`, socket Unix corto), `MockRegistryServer` HTTP local, builder de `probe-go:latest` y motor de Coverage Gates. |
| `suite_cli.py` | Todos los 25 flags de `jerboad` (efecto real: `sqlite`/`file`, `json`/`text`, `/metrics`, `--ui-addr`, TCP auth, `--vm-log-max-bytes`, `--snapshot-max-count`, `--runtime-dir` re-adopción), superficie eliminada (16 casos), todos los 85 comandos y 214 pares `(cmd, flag)` de `jerboa`, listas cerradas de `run`, `registry pat`/`repo`, `import`, `JERBOA_*` e `install.sh`. |
| `suite_config_and_net.py` | Todas las 46 claves de `unikernel.toml` (incluidos `[[stages]]`, `[templates]`/`[templates.vars.*]` y `[init]`), las 16 claves de `compose.yaml` + ficheros inválidos, y todos los métodos de red (VM-a-VM IP/DNS/alias con `--native-peering auto` y `off`, aislamiento `netA != netB`, UDP real `:9091/udp`, bloqueo metadata y `--spark-security public_egress=false`). |
| `suite_e2e.py` | **Escenarios E2E conjuntos** (Go API + `jerboa/mysql:latest` en red privada + bind-mount 9p RW y `:ro` + apagado y reinicio con persistencia; y Compose `up -> down -> up` con persistencia), carpetas 9p individuales (`RW`, `:ro`, `:copy`, rechazo snapshot), cadena `A -> B -> C` (17/17 checks), lenguajes reales (Rust, Node+pnpm, Python), imágenes oficiales (`nginx`, `redis`, `valkey`, `memcached`, `nats`, `postgres`), `burrow` metadatos POSIX, fallos (`kill -9`, corte red, 500T), seguridad privada (traversal, symlinks, tar-slip, tar bomb, `JERBOA_PULL_MAX_BYTES`, tamper 1 byte) y comprobación `CREATE_NO_WINDOW` en Windows. |

## Los 6 Coverage Gates obligatorios

Al finalizar, la suite falla (`exit 1`) si falta **un solo elemento** en cualquiera de estos 6 gates:
1. `cli_commands`: 100% de comandos/subcomandos descubiertos recursivamente en `jerboa --help`.
2. `cli_cmd_flags`: 100% de pares `(comando, flag)` descubiertos en `jerboa --help`.
3. `jerboad_flags`: 100% de flags descubiertos en `jerboad --help`.
4. `toml_keys`: 46/46 claves de `unikernel.toml`.
5. `compose_keys`: 16/16 claves de `compose.yaml`.
6. `env_vars`: 9/9 variables `JERBOA_*`.

## Uso y arquitectura CI en dos niveles

### Nivel 1 — PR Gate rápido y offline (`--profile quick`)
Ejecuta sin descargas del registro externo ni bases de datos: crawler recursivo `--help`, superficie eliminada, guards/modos de `jerboad`, VM real `probe-go` con carpetas compartidas `virtio-9p` (`RW`, `:ro`, `:copy`, rechazo de snapshot), todos los métodos de red (VM-a-VM IP/DNS/alias, aislamiento, UDP `:9091/udp`, metadata y `--spark-security`) y en Windows la comprobación `CREATE_NO_WINDOW`. Integrado en `.github/workflows/validate.yml` (`rust-kernel`).

### Nivel 2 — Gate completo 100% (`--profile full`)
Ejecuta las 103 comprobaciones y los **6 Coverage Gates al 100%**, fallando si falta un solo comando, flag, clave o variable. Integrado en:
- `.github/workflows/nightly.yml` (`verify-full-linux`, Linux x86_64 KVM).
- `.github/workflows/linux-arm64-e2e.yml` (`verify-arm64`, Linux ARM64 KVM en Raspberry Pi; respeta `JERBOA_VERIFY_NO_DOCKER=1` y detecta GICv2 vía `spark --capabilities` verificando el rechazo documentado de snapshots en GICv2 en lugar de crear/restaurar snapshots).
- `.github/workflows/windows-e2e.yml` (`e2e-tests` en Windows 11 WHP cuando `inputs.run` está vacío).
- `.github/workflows/release.yml`: **los 3 runners en paralelo bloquean cualquier promoción** sobre los binarios ensamblados del candidato (`verify-candidate-linux` x86_64 KVM, `verify-candidate-linux-arm64` ARM64 KVM y `verify-candidate-windows` Windows WHP).

### Ejecución local

```bash
python3 scripts/verify/full-suite.py \
  --profile full \
  --bin-dir /ruta/a/binarios-candidato \
  --out-dir /ruta/a/salida-informes \
  --install-sh /ruta/a/install.sh \
  --images-repo /ruta/a/jerboa-images \
  --platform-label "macOS ARM64"
```

- **Puertos efímeros libres:** `Harness.next_port()` asigna puertos libres del kernel (`127.0.0.1:0`) para evitar colisiones entre jobs concurrentes.
- **Disco en Linux:** en Linux selecciona `JERBOA_VERIFY_TMPDIR` → `RUNNER_TEMP` → `/var/tmp` para evitar agotar un `/tmp` en `tmpfs` de 2 GiB al crear el volumen de MySQL.
- **Filas `BLOQUEADO` / `NO APLICA` esperadas por plataforma:** `full-suite.py` exige `FALLA == 0` y 6/6 Coverage Gates al 100%; las filas `BLOQUEADO` aceptadas corresponden a dependencias opcionales ausentes en el runner (p. ej. `JERBOA_VERIFY_NO_DOCKER=1` en la Raspberry Pi para no tocar Docker, o toolchains opcionales `rust`/`node` si no están instalados), y `NO APLICA` a checks exclusivos de otra plataforma (`CREATE_NO_WINDOW` en Linux/macOS, `install.sh` en Windows).
- **Tests unitarios del harness:** `python3 -m unittest discover -s scripts/verify -p "test_*.py"` (ejecutado en cada PR por `.github/workflows/validate.yml`).
- Nunca toca `~/.jerboa` real ni realiza operaciones contra producción.
