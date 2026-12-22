#!/usr/bin/env python3
"""Package a built recipe into a deterministic files.tar.gz and meta.json.

Runs standalone in Python (no jerboa CLI required): collects the recipe's
executable, its ELF shared-library closure (and that of any ELF under rootfs/),
and all files and empty directories staged under dist/pkg/<name>/<version>/rootfs/.
Writes ~/.jerboa/packages/<name>/<version>/<platform-slug>/{files.tar.gz,meta.json}
for scripts/package-index.py and jerboa-images.
"""
import datetime
import gzip
import hashlib
import io
import json
import os
import platform
import re
import shutil
import stat
import struct
import subprocess
import tarfile
from pathlib import Path

BINARIES = {
    'python': 'python3',
    'redis': 'redis-server',
    'sqlite': 'sqlite3',
    'valkey': 'valkey-server',
    'postgresql': 'postgres',
    'mysql': 'mysqld',
    'mongodb': 'mongod',
}

LDD_PATH_RE = re.compile(r'(?:=>\s*)?(/[^\s]+)\s+\(0x[0-9a-fA-F]+\)')


def is_elf(path: Path) -> bool:
    try:
        with path.open('rb') as f:
            return f.read(4) == b'\x7fELF'
    except OSError:
        return False


def elf_platform(path: Path) -> str:
    try:
        with path.open('rb') as f:
            hdr = f.read(20)
        if len(hdr) >= 20 and hdr[:4] == b'\x7fELF':
            endian = '<' if hdr[5] == 1 else '>'
            machine = struct.unpack(endian + 'H', hdr[18:20])[0]
            if machine == 62:
                return 'linux/amd64'
            if machine == 183:
                return 'linux/arm64'
    except OSError:
        pass
    m = platform.machine().lower()
    if m in ('aarch64', 'arm64'):
        return 'linux/arm64'
    return 'linux/amd64'


def ldd_deps(path: Path) -> list[tuple[str, Path]]:
    """Return [(guest_rel_path, real_host_path), ...] for ELF shared libraries."""
    if not is_elf(path) or not shutil.which('ldd'):
        return []
    proc = subprocess.run(['ldd', str(path)], capture_output=True, text=True)
    if proc.returncode != 0:
        return []
    out: list[tuple[str, Path]] = []
    for line in proc.stdout.splitlines():
        line = line.strip()
        if not line or 'not a dynamic executable' in line or 'statically linked' in line:
            continue
        if 'not found' in line:
            raise SystemExit(f'Missing shared library for {path}: {line}')
        m = LDD_PATH_RE.search(line)
        if not m:
            continue
        lib = Path(m.group(1))
        if not lib.is_file():
            continue
        real = lib.resolve()
        guest = str(lib).lstrip('/')
        out.append((guest, real))
    return out


def main() -> None:
    name = os.environ['PACKAGE_NAME']
    version = os.environ['PACKAGE_VERSION']
    epoch = int(os.environ.get('SOURCE_DATE_EPOCH', '1704067200'))

    root = Path('dist/pkg') / name / version
    binary = root / BINARIES.get(name, name)
    if not binary.is_file():
        raise SystemExit('Missing built executable: ' + str(binary))

    plat = elf_platform(binary)
    plat_slug = plat.replace('/', '-')
    resources = root / 'rootfs'

    # guest_rel -> (kind: 'file'|'dir'|'symlink', host_path_or_linkname, mode)
    entries: dict[str, tuple[str, Path | str | None, int]] = {}

    if resources.exists():
        prog_guest = f'usr/local/bin/{binary.name}'
    else:
        prog_guest = binary.name
    entries[prog_guest] = ('file', binary.resolve(), (binary.stat().st_mode & 0o7777) or 0o755)

    elf_inputs: list[Path] = [binary.resolve()]

    if resources.exists():
        for p in sorted(resources.rglob('*')):
            rel = p.relative_to(resources).as_posix()
            if p.is_symlink():
                # Never dereference host symlinks (which could read host files
                # outside rootfs/); preserve safe guest symlinks as SYMTYPE and
                # reject relative symlinks that escape rootfs/.
                link_target = os.readlink(p)
                if not link_target.startswith('/'):
                    parent = os.path.dirname(rel)
                    norm = os.path.normpath(os.path.join(parent, link_target) if parent else link_target)
                    if norm == '..' or norm.startswith('../'):
                        raise SystemExit(f'Symlink {rel} -> {link_target} escapes rootfs')
                entries[rel] = ('symlink', link_target, 0o777)
            elif p.is_file():
                entries[rel] = ('file', p, (p.stat().st_mode & 0o7777) or 0o644)
                if is_elf(p):
                    elf_inputs.append(p)
            elif p.is_dir() and not any(p.iterdir()):
                entries[rel] = ('dir', None, (p.stat().st_mode & 0o7777) or 0o755)

    # Collect ELF shared library closures for the main binary and any staged ELF modules.
    seen_elfs: set[Path] = set()
    queue = list(elf_inputs)
    while queue:
        cur = queue.pop(0)
        if cur in seen_elfs:
            continue
        seen_elfs.add(cur)
        for guest, real in ldd_deps(cur):
            if guest not in entries:
                entries[guest] = ('file', real, (real.stat().st_mode & 0o7777) or 0o755)
                if real not in seen_elfs:
                    queue.append(real)

    home = Path(os.environ.get('HOME', str(Path.home())))
    out_dir = home / '.jerboa' / 'packages' / name / version / plat_slug
    out_dir.mkdir(parents=True, exist_ok=True)
    archive_path = out_dir / 'files.tar.gz'

    content_hash = hashlib.sha256()
    with archive_path.open('wb') as raw_out:
        with gzip.GzipFile(filename='', mode='wb', fileobj=raw_out, mtime=0) as gz:
            with tarfile.open(fileobj=gz, mode='w', format=tarfile.PAX_FORMAT) as tf:
                for rel in sorted(entries):
                    kind, host_path, mode = entries[rel]
                    ti = tarfile.TarInfo(name=rel)
                    ti.uid = 0
                    ti.gid = 0
                    ti.uname = ''
                    ti.gname = ''
                    ti.mtime = epoch
                    if kind == 'dir':
                        ti.type = tarfile.DIRTYPE
                        ti.mode = 0o755
                        ti.size = 0
                        tf.addfile(ti)
                    elif kind == 'symlink':
                        assert isinstance(host_path, str)
                        ti.type = tarfile.SYMTYPE
                        ti.linkname = host_path
                        ti.mode = 0o777
                        ti.size = 0
                        tf.addfile(ti)
                    else:
                        assert isinstance(host_path, Path)
                        data = host_path.read_bytes()
                        is_exec = bool(stat.S_IMODE(mode) & 0o111)
                        ti.type = tarfile.REGTYPE
                        ti.mode = 0o755 if is_exec else 0o644
                        ti.size = len(data)
                        tf.addfile(ti, io.BytesIO(data))
                        fsha = hashlib.sha256(data).hexdigest()
                        # Match internal/package/content.go digestEntries exactly:
                        # "<644|755> <sha256> <path>\n" over regular files sorted by path.
                        norm_mode = '755' if is_exec else '644'
                        content_hash.update(f'{norm_mode} {fsha} {rel}\n'.encode('utf-8'))

    archive_bytes = archive_path.read_bytes()
    meta = {
        'name': name,
        'version': version,
        'platform': plat,
        'program_path': '/' + prog_guest,
        'description': f'{name} {version} runtime',
        'runtime': name,
        'sha256': hashlib.sha256(archive_bytes).hexdigest(),
        'content_digest': 'sha256:' + content_hash.hexdigest(),
        'size': len(archive_bytes),
        'created': datetime.datetime.fromtimestamp(epoch, datetime.timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ'),
    }
    (out_dir / 'meta.json').write_text(json.dumps(meta, indent=2) + '\n')


if __name__ == '__main__':
    main()
