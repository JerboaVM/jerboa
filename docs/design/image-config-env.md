---
layout: default
title: "Design: configuring images from the environment"
description: "How an image declares its configuration templates and variables, how a run renders them, database initialization from the environment, and host folders."
nav_exclude: true
published: false
---

# Configuring images from the environment

Status: proposed, December 2026. Three parts, three pull requests:
templates (1), database initialization (2) and host folders (3).

## Problem

A unikernel has no shell, no entry point script and no `exec`: the kernel
runs one program. `jerboa run -e` sets the program's environment, which helps
only a program that reads it. nginx, haproxy, redis or prometheus read
files, and `POSTGRES_PASSWORD` or `MYSQL_ROOT_PASSWORD` do nothing, because
the official Docker images implement them in a shell script that runs before
the server. Today the only way to change a configuration file is to rebuild
the image, or to replace a whole directory with a volume.

## 1. Templates

### What the image declares

```toml
[templates]
files = ["/etc/nginx/nginx.conf", "/etc/nginx/conf.d/default.conf"]

[templates.vars.NGINX_PORT]
default = "80"
description = "Port nginx listens on, in the guest."

[templates.vars.NGINX_BASIC_AUTH]
secret = true          # never shown, never kept, not in the environment
required = false
multiline = false      # a line break would be a new directive
```

A template is the program's own configuration file with `${NAME}` where a
declared variable goes. Only declared names are replaced; `${other}`, `$var`
and anything else the program's syntax uses are left alone, and `$${NAME}`
writes a literal `${NAME}`. There are no conditionals or functions: a
template is a file a reader of the program's documentation can read.

### Where the rendered files go

The per-VM boot disk is an APFS/reflink clone of the stored image, and
`burrow` can make, list, read and dump a file system but not change one. The
options were:

| Option | Cost per start | Digest of what boots | Secret on the host |
|---|---|---|---|
| Rebuild the VM's root disk with the rendered files (`burrow dump` + `mkfs`) | a full copy and a `mkfs` of the whole image (seconds for a database), no clone | a new disk per run, unverifiable | in a large disk |
| Write into the clone in place | needs a Burrow writer on the host (does not exist) | the clone is no longer the verified image | in the root disk |
| **A small Burrow volume of the VM's own, mounted read-only** | one `mkfs` of a few KiB (~10 ms) | the root disk is the verified image, unchanged | in a 0600 file of a few MiB, removed with the VM |
| A 9p share of a host directory | none | unchanged | in a host directory |

The volume wins: the boot disk stays bit for bit the image whose digest was
verified, the cost does not grow with the image, and it works with Spark and
the kernel as released. (9p would work too once Spark's configuration file
exposes shared folders, see part 3; the volume needs nothing from Spark.)

A volume is mounted on a directory, and a template sits among files that are
not templates (`nginx.conf` next to `mime.types`). So the build moves things
around:

- each template `F` is copied to `/.jerboa/templates/F` (its source);
- `/.jerboa/config/F` holds `F` rendered with the defaults;
- `F` becomes a symbolic link to `/.jerboa/config/F`;
- `/.jerboa/templates.json` says which files are templates and which
  variables there are.

At run time the daemon reads `templates.json` and the sources from the
stored disk with `burrow cat`, renders them with the run's values into a
volume, and mounts it read-only on `/.jerboa/config`. The links now lead to
the run's files. The kernel resolves an absolute link from the guest's root
across the mount.

Why this layout:

- **Digest and reproducibility.** Everything the image says about its
  templates is inside its disk, under the disk's digest; the manifest and the
  recipe are unchanged. A recipe is parsed with unknown fields refused, so a
  new manifest field would make every image that uses templates impossible to
  pull with Jerboa 0.1.1. With the layout above an older Jerboa pulls and
  runs the image with its defaults. The same inputs give the same disk (the
  templates are part of the content UUID). What a run renders is a function
  of the image and the run's values.
- **Secrets.** A variable declared `secret` is removed from the run's
  environment before the VM is created: it is not in the VM's record,
  `inspect`, the state file, the environment the program sees, or any error
  (errors name variables, never values). It exists in the rendered file only,
  on a 0600 disk under the daemon's data directory that is removed with the
  VM. The rendered tree is staged in that disk's own private directory and
  removed once the disk is made.
- **Lifecycle.** The volume is made when the VM is created and kept for its
  life: a restart, a stop and start, a restart policy or a snapshot reuse
  it, so a secret is never needed again. It is removed with the VM; one a
  crash left between rendering it and registering its VM is removed when the
  daemon starts.

Bounds (a Spec comes from an image, which may come from a registry): 64
templates, 128 variables, 256 KiB per template and per rendered file, 4 MiB
rendered per run, 64 KiB per value, no NUL in a value, no line break unless
the variable is `multiline`.

## 2. Database initialization

Docker's `POSTGRES_PASSWORD`, `POSTGRES_USER`, `POSTGRES_DB`,
`MYSQL_ROOT_PASSWORD`, `MYSQL_USER`, `MYSQL_PASSWORD` and `MYSQL_DATABASE`
apply the first time a data directory is initialized, and never again.

The image declares the engine and where its data is:

```toml
[init]
engine = "postgres"                 # or "mysql"
data = "/var/lib/postgresql/data"   # the volume whose first use is the init
port = 5432
user = "postgres"                   # postgres: the bootstrap account
password = "postgres"
database = "postgres"
```

The engine's variables are the image's whether `[templates.vars]` declares
them or not (the build adds the missing ones; the passwords secret), so they
share the rules above. The daemon knows what
each engine's variables mean (as the official images' scripts do) and makes
the SQL itself, with proper quoting: a template language able to quote SQL
would be a programming language.

**When.** The first run that gives one of the engine's variables and mounts a
writable volume on `data` without the daemon's initialization record for it
(`jerboa-init.json` beside the volume's disk, written with `durable`;
seeding, formatting or restoring the volume removes it first, so a crash in
between leaves no record rather than a stale one). A run with
the variables and no volume there is refused: without a volume the data, and
the initialization, are gone at the next start, and a restart would come up
with the package's default password.

**How, without exposing the default password.** The first start of a fresh
volume boots twice:

1. a short-lived VM with the same image and volume, publishing nothing but a
   private forward on `127.0.0.1` and an ephemeral port;
2. PostgreSQL: the daemon connects through it with the package's
   bootstrap account and runs the statements (a minimal client of the
protocol in `internal/dbinit`, standard library only), sending the password
   as a SCRAM-SHA-256 verifier computed on the host, so the plain password
   never reaches the guest, its logs or its catalogs. MySQL: the statements
   go in `/.jerboa/config/.init.sql` on the short-lived VM's configuration
   volume, which the image runs with `mysqld --init-file=...` (an argument,
   not a `conf.d` file, which a volume on `conf.d` would hide) before it
   listens; the daemon waits for the protocol's handshake. The real VM's
   file is empty;
3. the short-lived VM is stopped cleanly, its configuration volume (with the
   MySQL statements) is removed, the volume is recorded as initialized, and
   the real VM starts with the ports the user asked for.

If the bootstrap account no longer works (a volume initialized by hand
before this existed), nothing is changed, the volume is recorded, and the
run says the variables were not applied, as Docker's images do when the data
directory is not empty. MySQL has no such check (it would need the
`caching_sha2_password` exchange): a volume without the record is
initialized.

The run holds the daemon's lock on runs throughout, bounded to three
minutes. On Linux the short-lived VM also takes an address on the default
network, for the forward to lead to: guest networks are switches inside the
daemon, so the guest's own address is not reachable from the host.

Alternatives: initializing on the real VM through its published port
exposes the package's default password on that port until the hook runs;
fixing the password at build time needs a private package index; an
`exec`-based entry point needs kernel work that is not planned.

## 3. Host folders

The kernel (0.2.0) has virtio-9p and mounts host folders (`fs/share.rs`:
every call goes to the host, so the guest sees host changes at once), and
Spark 0.2.1 has the device and a 9p server, reachable from its development
command line (`--share TAG=PATH[,ro]`, mounts `virtfs<N>:/path`). What is
missing is in Spark's configuration file, which is how Jerboa starts it:
there is no field for shared folders, so a VM started by Jerboa cannot have
one, and `spark --capabilities` does not announce them.

Until Spark has that, Jerboa offers the honest half: `-v ./dir:/path:copy`
copies a host directory into an ephemeral volume when the VM is created,
removed with the VM. It does not synchronize, and the `:copy` suffix says so:
a plain `-v ./dir:/path` is refused with that explanation, and becomes the
live folder (9p) once Spark exposes it, without changing what any existing
command means.

The Spark work, for the Spark repository (not done here):

- `"shared-folders": [{"tag": "virtfs0", "path_on_host": "/abs", "is_read_only": true}]`
  in the JSON configuration, filling `VmSpec.shares`, validated like drives
  (absolute, existing directory, at most `MAX_SHARES`);
- the sandbox profile already grants the paths (`sandbox/mod.rs`);
- `"shared_folders": true` in `spark --capabilities`;
- snapshots: refuse a VM with shared folders, or record them, as for drives.
