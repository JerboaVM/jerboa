#!/usr/bin/env python3
"""
Orquestador principal de la suite de verificación 100% exhaustiva de Jerboa.

Garantía obligatoria (6 Coverage Gates al 100%):
  1. `cli_commands`:   100% de comandos y subcomandos descubiertos en `jerboa --help`.
  2. `cli_cmd_flags`:  100% de pares (comando, flag) descubiertos en `jerboa --help`.
  3. `jerboad_flags`:  100% de flags descubiertos en `jerboad --help`.
  4. `toml_keys`:      100% de las 46 claves de `unikernel.toml`.
  5. `compose_keys`:   100% de las 16 claves de `compose.yaml`.
  6. `env_vars`:       100% de las 9 variables `JERBOA_*`.

Además ejecuta pruebas reales end-to-end (individuales y conjuntas: Go API +
MySQL en red interna privada + carpetas compartidas 9p RW y :ro + apagado y
reinicio verificando persistencia), lenguajes reales, imágenes oficiales,
fallos, seguridad privada y comprobación de ventanas de consola en Windows.

Aislamiento total: usa HOME/USERPROFILE, TMPDIR y socket Unix propios; nunca
toca `~/.jerboa` real ni deja procesos huérfanos.

Uso:
  python3 scripts/verify/full-suite.py \\
    --bin-dir /ruta/a/binarios-candidato \\
    --out-dir /ruta/salida-informes \\
    [--install-sh /ruta/a/install.sh] \\
    [--images-repo /ruta/a/jerboa-images] \\
    [--platform-label "macOS ARM64"]
"""

from __future__ import annotations

import argparse
import platform
import sys
from pathlib import Path

# Ensure sibling modules in scripts/verify/ are importable regardless of cwd
sys.path.insert(0, str(Path(__file__).resolve().parent))

from harness import Harness
from suite_cli import (
    run_build_images_registry_volume_tests,
    run_cli_core_and_granular_flags,
    run_import_and_install_sh,
    run_jerboad_limits_and_readopt,
    run_jerboad_tests,
    run_removed_surface,
    run_run_closed_lists_and_lifecycle,
)
from suite_config_and_net import (
    run_compose_full_coverage,
    run_network_methods,
    run_toml_full_coverage,
)
from suite_e2e import (
    run_chain_abc,
    run_faults_and_security,
    run_joint_e2e_stacks,
    run_official_images_and_burrow,
    run_real_languages,
    run_shared_folders_tests,
    run_windows_no_console_check,
)


def main() -> int:
    ap = argparse.ArgumentParser(description="Suite de verificación 100% exhaustiva de Jerboa")
    ap.add_argument("--bin-dir", required=True, type=Path, help="Directorio con jerboa, jerboad, burrow, spark, jkernel")
    ap.add_argument("--out-dir", required=True, type=Path, help="Directorio donde escribir MATRIX.md y summary.json")
    ap.add_argument(
        "--profile",
        choices=("full", "quick"),
        default="full",
        help="full: 100%% de cobertura + E2E con imágenes oficiales (RC/nightly); quick: PR gate rápido y offline",
    )
    ap.add_argument("--install-sh", type=Path, default=None, help="Ruta opcional a install.sh del candidato")
    ap.add_argument("--images-repo", type=Path, default=None, help="Ruta opcional al repo jerboa-images para bases locales")
    ap.add_argument("--prebuilt-probe", type=Path, default=None, help="ELF Linux precompilado de probe-go para hosts sin Go")
    ap.add_argument("--prebuilt-mysql-api", type=Path, default=None, help="ELF Linux precompilado de go-mysql-api para hosts sin Go")
    ap.add_argument("--platform-label", default=f"{platform.system()} {platform.machine()}")
    args = ap.parse_args()

    h = Harness(
        bin_dir=args.bin_dir,
        out_dir=args.out_dir,
        platform_label=args.platform_label,
        install_sh=args.install_sh,
        images_repo=args.images_repo,
        prebuilt_probe=args.prebuilt_probe,
        prebuilt_mysql_api=args.prebuilt_mysql_api,
    )
    try:
        # 1. Inventario automático recursivo de jerboa y jerboad
        h.discover_help()

        # 2. Daemon aislado principal
        h.start_daemon(native_peering="auto")

        # 3. Imagen multi-herramienta probe-go:latest
        h.build_probe_image()

        if args.profile == "quick":
            # Nivel 1 — PR Gate rápido y 100% offline (sin pulls de registry externo ni MySQL/Postgres)
            run_jerboad_tests(h)
            run_removed_surface(h)
            run_shared_folders_tests(h)
            run_network_methods(h)
            run_windows_no_console_check(h)

            h.write_reports(None, profile="quick")
            c = h.counts()
            print(
                f"[{args.platform_label} | quick] TOTAL={len(h.rows)} "
                f"PASA={c['PASA']} FALLA={c['FALLA']} BLOQUEADO={c['BLOQUEADO']} NO_APLICA={c['NO APLICA']}"
            )
            print(f"Informes escritos en: {args.out_dir / 'MATRIX.md'} y {args.out_dir / 'summary.json'}")
            return 0 if c["FALLA"] == 0 else 1

        # Nivel 2 — Suite completa 100% (RC y Nightly)
        # 4. Bloque CLI + jerboad + superficie eliminada + registry mock + install.sh
        run_jerboad_tests(h)
        run_jerboad_limits_and_readopt(h)
        run_removed_surface(h)
        run_cli_core_and_granular_flags(h)
        run_build_images_registry_volume_tests(h)
        run_run_closed_lists_and_lifecycle(h)
        run_import_and_install_sh(h)

        # 5. Bloque configuración completa (unikernel.toml + compose.yaml) y métodos de red
        run_toml_full_coverage(h)
        run_compose_full_coverage(h)
        run_network_methods(h)

        # 6. Bloque E2E conjunto (Go + MySQL + red interna + bind 9p + persistencia),
        #    9p individual, cadena A->B->C, lenguajes reales, oficiales, fallos y seguridad
        run_joint_e2e_stacks(h)
        run_shared_folders_tests(h)
        run_chain_abc(h)
        run_real_languages(h)
        run_official_images_and_burrow(h)
        run_faults_and_security(h)
        run_windows_no_console_check(h)

        # 7. 6 Coverage Gates al 100%
        gates_ok, gates = h.run_coverage_gates()
        h.write_reports(gates, profile="full")
        c = h.counts()
        print(
            f"[{args.platform_label}] TOTAL={len(h.rows)} "
            f"PASA={c['PASA']} FALLA={c['FALLA']} BLOQUEADO={c['BLOQUEADO']} NO_APLICA={c['NO APLICA']} "
            f"| GATES={'OK' if gates_ok else 'FAIL'}"
        )
        for name, g in gates.items():
            status = "OK" if not g["missing"] else f"MISSING({len(g['missing'])}): {g['missing'][:5]}"
            print(f"  - gate {name}: {g['covered']}/{g['total']} -> {status}")
        print(f"Informes escritos en: {args.out_dir / 'MATRIX.md'} y {args.out_dir / 'summary.json'}")
        return 0 if (c["FALLA"] == 0 and gates_ok) else 1
    finally:
        h.cleanup()


if __name__ == "__main__":
    raise SystemExit(main())
