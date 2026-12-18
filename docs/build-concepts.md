---
layout: default
title: Build Concepts
description: "What happens when you run jerboa build: unikernels, the one-process model, language drivers, packages, volumes and the unikernel.toml reference."
nav_order: 3
---

# Build Concepts
{: .no_toc }

This page explains everything that happens when you run `jerboa build`, from
first principles. It assumes no prior knowledge of unikernels. If a build or a
boot fails, check [Troubleshooting]({% link troubleshooting.md %}) for the
exact error message.

## Table of contents
{: .no_toc .text-delta }

1. TOC
{:toc}

---

## What Is A Unikernel?

A container packages your app plus a userland and shares the host's Linux
kernel. A **unikernel** goes further in the other direction: it packages your
app plus a *minimal kernel* into a single bootable disk image, and runs it as
its own virtual machine.

Jerboa images boot **Jerboa's Rust kernel**
([JerboaVM/jerboa-kernel](https://github.com/JerboaVM/jerboa-kernel)), a small
kernel purpose-built to run exactly one application, on the Spark hypervisor.
There is:

- **no shell** — nothing interprets scripts inside the guest
- **no init system** — the kernel boots straight into your program
- **no other processes** — your program is the only thing that will ever run

What you gain: strong isolation (hardware VM boundary), small images, fast
boot, and a tiny attack surface. What you give up is described next, because it
is the single most important thing to understand about unikernels.

## The One-Process Model

The kernel runs **one program**. It implements threads, sockets, files,
and most Linux system calls your program needs — but it has **no `exec`**:
nothing in the guest can start another program. By default it has **no
`fork`** either: the call fails with `ENOSYS` ("Function not implemented"), and
a program that tries to launch a child process fails at runtime, with whatever
message the program prints for that error.

`fork` without `exec` is a capability an image asks for. A server that forks
copies of *itself* — PostgreSQL's backend per connection, a pre-fork worker
pool — runs with it:

```toml
[program]
fork = 128   # the most processes at once, the first one included
```

The copies share memory the way Linux processes do (copy-on-write, shared
anonymous memory, `/dev/shm`, System V segments), wait for and signal each
other, and the VM ends when the first process ends. Leave it out for a
program that does not fork: the kernel then does no work for processes.

Practical consequences:

- **Setup tools that run other programs cannot run in the guest.**
  PostgreSQL's `initdb` runs `postgres` as a child program, so it can never
  run inside a unikernel. The solution is to do that work *at build time*: the
  first-party `postgresql` package ships a data directory that `initdb` made
  when the package was built.
- **Docker-style entrypoint shell scripts do not work.** There is no `sh` to
  run them. The image must point directly at the real binary, and what an
  entry point would do with environment variables (`POSTGRES_PASSWORD`,
  `MYSQL_ROOT_PASSWORD`...) is done at build time, in the program's own
  configuration, or once over its own protocol.
- **Process managers and cron daemons do not work.** Multi-threading is fine,
  and so are copies of the program made with `fork` (with the capability);
  starting other programs is not.

When you see a boot failure that mentions `popen`, `fork`, `Function not
implemented`, or a kernel line `unimplemented system call <n>` (logged once per
missing call), this model is almost always the reason. `jerboa build` also
warns of the system calls it finds in your program that the kernel does not
have (see [Preflight Checks](#preflight-checks)). `jerboa logs` recognizes a
set of known failure messages (missing shared libraries, out of memory, a full
disk and others) and prints an explanation automatically.

## What A Build Produces

`jerboa build` assembles three things into a bootable **Burrow disk image** (the
Rust kernel's file system), which the daemon writes with `burrow mkfs`:

1. **Your program** — a Linux ELF binary (compiled from your source, taken
   from a package, or given directly as a file path).
2. **A filesystem tree** — your source files, package files (runtimes, shared
   libraries), and any empty directories you declared.
3. **A manifest** — the boot contract: which program to start, its
   `arguments`, its `environment`, and where every file lives. You do not
   write this manifest; Jerboa generates it.

The result is stored in the daemon's image store under `name:tag`, and
`jerboa run name:tag` boots it as a VM. Metadata like default memory, CPUs,
and port publishes ride along in the image manifest.

The image is named by the SHA-256 of its disk, and the same program, files,
arguments and environment give the same disk: rebuilding unchanged code
gives the same digest. Every file in the image, and the file system itself,
is stamped `SOURCE_DATE_EPOCH` when it is set and 1980-01-01 otherwise, not
the time of the build; the manifest's `created` is still the time of the
build.

### Software bill of materials

Every build also writes a **software bill of materials** (SBOM): a
[CycloneDX 1.6](https://cyclonedx.org/) document listing what the image
contains. The daemon stores it with the disk, `jerboa images sbom <ref>`
prints it, and `jerboa build --sbom <file>` also writes it to a file. It lists:

| Source | Components | Package URL |
|---|---|---|
| Packages from `--pkg`, `[build] pkgs` or a language driver | name, version, platform, archive SHA-256 | `pkg:generic/eyberg/python@3.12.0?platform=linux%2Famd64` |
| Go binaries: the program and any ELF from your project or a stage | the Go toolchain and every module compiled in, from the binary's build info | `pkg:golang/github.com/spf13/cobra@v1.10.2`, `pkg:golang/stdlib@1.24.0` |
| npm modules: each `node_modules/<module>/package.json` | name, version, declared license | `pkg:npm/express@4.19.2` |
| Python distributions: each `*.dist-info/METADATA` or `*.egg-info/PKG-INFO` | name, version, declared license | `pkg:pypi/flask@3.0.3` |
| Rust: `Cargo.lock` of the project | every crate from a registry or git, with its checksum | `pkg:cargo/serde@1.0.200` |

The document's subject (`metadata.component`) is the program the image runs,
with its SHA-256, and the image's platform is the `jerboa:platform` property.
Scanners that read CycloneDX, such as osv-scanner, can check it for
known vulnerabilities.

The same inputs give the same document: components are sorted, the serial
number is derived from the content, and the timestamp is `SOURCE_DATE_EPOCH`
(left out when it is unset). A `Cargo.lock` also pins crates used only to
build or test, so a Rust image's list can be longer than what it links.

### What kind of binary can boot?

The program must be a **Linux ELF binary for x86_64** (or arm64). It can be:

- **Statically linked** (a Go binary with `CGO_ENABLED=0`, a Rust binary
  built for `x86_64-unknown-linux-musl` or `aarch64-unknown-linux-musl`):
  nothing else is needed.
- **Dynamically linked**: then its *dynamic loader* (e.g.
  `/lib64/ld-linux-x86-64.so.2`) and *every shared library* it needs must
  also be inside the image. Packages ship these in their `sysroot/`.

A Windows `.exe` or a macOS binary can never boot. Jerboa's language drivers
always cross-compile for Linux, so you do not have to think about this unless
you bring your own binary.

## Language Drivers

`jerboa build <dir>` detects the project type from marker files, or you can
force it with `--lang` / `[build] lang`:

| Lang | Detected by | What it does |
|---|---|---|
| `go` | `go.mod` | `go build` with `CGO_ENABLED=0`, `GOOS=linux`, `-trimpath`, stripped symbols → static ELF |
| `rust` | `Cargo.toml` | `cargo build --release --target <arch>-unknown-linux-musl` (`x86_64` or `aarch64`, the host's architecture) → static ELF (install the target once, e.g. `rustup target add x86_64-unknown-linux-musl`) |
| `node` | `package.json` | Install production dependencies when manifests, lockfiles, runtime or platform change, or `node_modules/` is absent; ships your sources, `node_modules` (without its `.bin` launchers) and the Node runtime package (version from `engines.node`, default 20). Symlinks to files inside the project are packaged with their target's content |
| `python` | `pyproject.toml` or `requirements.txt` | `pip install` into `packages/` as **Linux wheels** (`manylinux` for x86_64 or aarch64, whatever your host OS is); ships sources plus the Python runtime package (version from `requires-python`, default 3.12); sets `PYTHONPATH=/packages` |
| `raw` | never auto-detected | no compilation; the program comes from a package (see below) |

For interpreted languages the *program* is the runtime binary (node, python)
and your script is passed as the **entrypoint** — argv[1] of the runtime.

### Raw mode

`lang = "raw"` is for anything prebuilt: databases, JVM apps, compiled
binaries from the ops ecosystem. Nothing is compiled; the program is resolved
from the files of the packages you declare. Which binary runs is decided by,
in priority order:

1. `[program] path` in `unikernel.toml`, plus `[program] args`
2. the `Program`/`Args` that the ops package itself declares in its
   `package.manifest` — so for well-formed ops packages you can omit
   `[program]` entirely

An ops `package.manifest` is read the way ops reads it. `Program` is the file
that runs: an absolute path inside the package's `sysroot/`
(`/usr/lib/jvm/jdk-20.0.1/bin/java`), or `<name>_<version>/<binary>` for the
binary at the top of the package, which lands at `/<binary>`. `Args` is the
whole argv, so its first element is argv[0] and the program gets `Args[1:]`
as its arguments. In many packages argv[0] is not a path into the package
(`java`, or even a first option such as `-b` that ops drops the same way), so
it never chooses the program. The one exception: when `Args[0]` is an
absolute path to a copy of the `Program` binary
(`eyberg/postgresql`: `/usr/local/pgsql/bin/postgres`), the program runs from
there, because the kernel sets argv[0] to the path it runs the program from
and such programs find their installation through argv[0].

## Packages

A **package** is a versioned bundle of prebuilt files — a language runtime, a
database server, shared libraries — that gets merged into your image. Two
sources exist:

- **`ops`** (default): the [nanovms/ops](https://ops.city) ecosystem at
  `repo.ops.city`. Thousands of prebuilt packages, addressed as
  `<namespace>/<name>:<version>` (e.g. `eyberg/postgresql:11.3.0`). Ops
  packages ship a `sysroot/` tree (libraries, data files) that is preserved
  in the image, and a `package.manifest` describing how to start the program.
  As under ops, the image gets that `sysroot/` tree and the program the
  manifest names (`<name>_<version>/<binary>` lands at `/<binary>`), and
  nothing else from the package: a `README.md`, `config.json` or `data/`
  directory next to `sysroot/` stays out.
- **`jerboa`**: the first-party index, the recommended source: packages
  built in Jerboa's CI from upstream releases (source or the project's own
  binaries), for linux/amd64 and linux/arm64, with the defaults of the
  official Docker images — `postgresql`, `mysql`, `redis`,
  `valkey`, `nginx`, `haproxy` and more. It will become the default in the
  future; today `ops` is the default source, so name it.

Declare packages in `unikernel.toml` so builds need no flags:

```toml
[build]
lang = "raw"
pkgs = ["postgresql:18.7"]
pkg_source = "jerboa"
```

or pass them per-build with `--pkg <ref>` (repeatable). Flags append to the
`pkgs` list; an explicit `--pkg-source` flag overrides `pkg_source`.

Useful commands:

```sh
jerboa pkg search postgres        # search the remote index
jerboa pkg get mysql:8.4.11 --source jerboa
jerboa pkg list                   # locally cached packages
```

Node and Python builds resolve their runtime package **automatically**
(`node:20`, `python:3.12`) — you only declare extra packages. With the ops
source the runtime comes from the `eyberg` namespace only; when it has no
package for that version or architecture the build fails rather than take
another publisher's, and `--pkg <namespace>/node:20` picks one explicitly.

If a file from your project and a file from a package land at the same path in
the image (for example, both ship a `README.md` at the root), **your project's
file wins**, just like a `COPY` in a Dockerfile replaces what the base image had
there. Two packages that place different files at the same path still fail the
build.

Runtimes ship ELF files that the program never loads: the `.o` files of
native extensions (Ruby gems, Erlang), and the native libraries of every
platform inside JVM and Node applications (FreeBSD, arm64, x86). They are
copied into the image like any data file. The build checks what the program
does load: the program, its interpreter and the shared libraries it needs,
all for the image's platform. A package whose ELF files are all for another
platform is refused with `platform mismatch`: it is the wrong package for
that platform (some ops packages are published under the wrong architecture).

The libraries glibc loads by itself at run time (`libgcc_s.so.1` and the NSS
modules `libnss_dns.so.2` and `libnss_files.so.2`) are checked too, but one
whose own dependencies are missing is left out with a warning instead of
failing the build: the program starts without it, as it does under ops (a
`libnss_dns.so.2` without its `libresolv.so.2` only means glibc's own name
lookups through NSS do not work).

Jerboa never copies libraries from the build host into an image: an image
holds only what its packages and your project ship, so the same build gives
the same image on any machine. Ops does not copy them either when it builds
from a package; the packages that seemed to need it ship their dynamic linker
and libc themselves.

On an Apple Silicon Mac, packages are downloaded in their ARM64 variant. See
[Using Jerboa on macOS]({% link macos-guide.md %}#building-images-for-the-mac).

## The Program Path (And Its Trap)

For raw builds, `[program] path` is matched against the package's files by
exact path, path suffix, or basename. **Always give the full in-image path**
when the package ships an install tree:

```toml
[program]
path = "/usr/local/bin/postgres"   # ✓
# path = "postgres"                # ✗ may match a stub at the image root
```

Two things go wrong with bare names:

1. Some packages ship a same-named **launcher stub at the image root**
   (`/postgres`) alongside the real binary. The basename match finds the stub.
2. Programs like PostgreSQL locate their install prefix (`../share`, `../lib`)
   through their own executable path (`/proc/self/exe`), and resolve
   `$ORIGIN`-relative shared libraries the same way. Run from the wrong path,
   they fail with `could not locate my own executable path`.

Jerboa executes the program *from its real package location* when you give the
full path, so both mechanisms work.

## Environment Variables

Environment baked into the image comes from three layers; later layers win:

1. the ops package's `package.manifest` `Env` (e.g. `HOME`, paths the runtime
   expects)
2. the language driver (e.g. `PYTHONPATH=/packages` for pip installs)
3. `[env]` in `unikernel.toml` — your values, highest priority

When none of these layers sets `HOME`, the build sets it:

- when a package ships its own `/etc/passwd`, to the home directory of the
  user the program runs as (user ID 0 unless `[program] user` says
  otherwise);
- otherwise, for a program that runs as root (no `[program] user`, or user ID
  0), to the one directory the packages put under `/home`, if there is
  exactly one (`eyberg/opencloud` keeps its configuration in
  `/home/eyberg`), and to `/root` if there is none or several.

A home directory the image does not have is created empty, for root only. A
program run as another user that has no entry in a package's `/etc/passwd`
gets no `HOME`.

`jerboa run -e KEY=VALUE` adds/overrides at run time, for programs that read
their configuration from the environment. It does not change the program's
arguments: those are the image's, and changing them means building again.
For a program that reads a file instead, make the file a template (below).

A value may hold spaces, tabs and any other character except a line break or
a NUL: the environment reaches the VM one variable per line, so a value on
several lines is refused with an error that names the variable. A value on
several lines reaches the image's configuration files only, through a
template variable declared `multiline` (below).

A variable the image does not declare (as a template variable, a secret or
one its `[init]` reads) is still passed to the program, as Docker passes
the environment, and `jerboa run` and `jerboa compose up` print a notice
naming it: it configures nothing in the image unless the program reads it
from its environment. An image with no `[templates]` and no `[init]` is
configured through its environment only, and its runs print no notice.
`jerboa inspect` hides the value of every variable whose
name says it is a credential, declared or not. The name is split into words
at `_`, `-`, `.` and camelCase (`dbPassword` is `DB` and `PASSWORD`) and the
words are compared whole:

- a word that is, or ends with, `PASSWORD`, `PASSWD`, `PASSPHRASE`,
  `SECRET`, `TOKEN`, `CREDENTIAL(S)`, `CREDS`, `APIKEY`, `PRIVATEKEY`,
  `SECRETKEY`, `ACCESSKEY` or `AUTHKEY` (`DB_PASSWORD`, `NGROK_AUTHTOKEN`);
- the words `PASS`, `PWD`, `PW` and `KEY`, except `PUBLIC_KEY` and the
  shell's own `PWD`;
- `AUTH` or `AUTHORIZATION` as the last word, or before `HEADER`, `VALUE`,
  `STRING` or `DATA` (`BASIC_AUTH`, `HTTP_AUTHORIZATION`), but not
  `AUTH_URL` or `AUTHORIZATION_SERVER`.

A word with `PASSWORD`, `PASSWD`, `PASSPHRASE`, `SECRET`, `TOKEN`,
`CREDENTIAL`, `APIKEY` or `PRIVATEKEY` run into others (`MYSECRETVALUE`) is
hidden too, except ordinary words such as `TOKENIZER`, `SECRETARY` and
`PASSWORDLESS`. A name ending in `_FILE`, `_PATH` or `_DIR`
(`POSTGRES_PASSWORD_FILE`) holds where a credential is, and is shown, as are
`PRIVATE_NETWORK` and `AUTH_URL`. A doubtful name such as
`AWS_ACCESS_KEY_ID` is hidden. To hide any other
variable, declare it a secret in the image.

In the value of any other variable, `jerboa inspect` also hides the password
of a URL written `scheme://user:password@host` (`DATABASE_URL=postgres://app:****@db/app`):
the user and the rest of the URL stay. A password with an unencoded `/`, `?`,
`#` or `,` is not recognized as one; declare such a variable a secret.

## Configuration Templates

Most servers read a configuration file, not their environment. An image
makes such a file a **template**, and each `jerboa run` renders it from its
`-e` and `--env-file` values before the VM starts:

```toml
[templates]
files = ["/etc/nginx/conf/nginx.conf"]

[templates.vars.NGINX_PORT]
default = "80"
description = "Port nginx listens on, in the guest."

[templates.vars.ADMIN_PASSWORD]
required = true        # a run without it is refused
secret = true          # never shown or kept; reaches the program only through the file
```

```nginx
server {
    listen ${NGINX_PORT};
    ...
}
```

```sh
jerboa run my-nginx -e NGINX_PORT=8080 -p 8080:8080
```

- `${NAME}` is replaced by the value of a variable declared in
  `[templates.vars]`. Anything else (`$host`, `${other}`) is left as it is,
  so a file keeps the syntax of its program; `$${NAME}` writes `${NAME}`.
  There are no conditionals: the file is the program's own file.
- A variable has a `default`, or is `required`, or neither (the empty
  string). `multiline = true` lets its value hold line breaks; otherwise a
  value with one is refused, since in most configuration files a line break
  starts a new directive. Values may hold spaces.
- A template inserts the value as it is, with no quoting: a value with a
  quote, a `;` or a `#` can break the file or add to it. `pattern` is a
  regular expression ([RE2 syntax](https://github.com/google/re2/wiki/Syntax))
  the whole value must match, the default included; a run with a value
  outside it is refused with an error that names the variable and the
  pattern, never the value. Give every variable the pattern of what its
  place in the file can take:

  ```toml
  [templates.vars.NGINX_PORT]
  default = "80"
  pattern = "[0-9]{1,5}"

  [templates.vars.REDIS_PASSWORD]   # requirepass "${REDIS_PASSWORD}"
  secret = true
  pattern = '[^"\\]*'             # no double quote or backslash
  ```

  A program that rejects its configuration often prints the line, value
  and all: a `secret` variable without a pattern can end up on the console.
- A `secret` variable is removed from the VM's environment before the VM is
  created: it is not in `jerboa inspect`, the daemon's state, its logs or
  any error, and the program sees it only in the rendered file. The other
  variables stay in the environment as well, except a `multiline` one whose
  value holds a line break: the environment cannot carry it, so that value
  reaches the program only through the rendered files.
- The image itself holds every template rendered with its defaults (when no
  variable is required), so it runs as it is, also on an older Jerboa.

How it works: the build moves each template `F` to `/.jerboa/templates/F`,
writes `/.jerboa/config/F` rendered with the defaults, and makes `F` a link
to `/.jerboa/config/F`; `/.jerboa/templates.json` lists the templates and
variables. A run renders the templates into a small volume of the VM's own,
mounted read-only on `/.jerboa/config`, so the links lead to the run's files;
the rest of the image, and its digest, are unchanged. The volume is kept for
the VM's life (restarts reuse it) and removed with it. `/.jerboa` is Jerboa's:
an image may not have files there, and neither a volume nor a live folder
may be mounted there or under it.

Limits: 64 templates of at most 256 KiB, 128 variables, 64 KiB per value.

## Database Initialization

The official PostgreSQL and MySQL container images create a user, a password
and a database from `POSTGRES_PASSWORD` or `MYSQL_ROOT_PASSWORD` the first
time they start on an empty volume, with a shell script. A unikernel has no
shell; an image with `[init]` gets the same variables from the daemon:

```toml
[init]
engine = "postgres"                 # postgres | mysql
data = "/var/lib/postgresql/data"   # where the data volume is mounted
port = 5432                         # the port the server listens on
user = "postgres"                   # postgres: the account the data directory
password = "postgres"               # was made with, and its database
database = "postgres"
```

```sh
jerboa volume create pgdata --size 2G \
  --seed-pkg postgresql:18.7 --pkg-source jerboa --src /var/lib/postgresql/data
jerboa run my-postgres -v pgdata:/var/lib/postgresql/data -p 127.0.0.1:5432:5432 \
  -e POSTGRES_PASSWORD=... -e POSTGRES_USER=app -e POSTGRES_DB=shop
```

| Engine | Variables |
| --- | --- |
| `postgres` | `POSTGRES_PASSWORD` (required to initialize), `POSTGRES_USER` (default: `[init] user`), `POSTGRES_DB` (default: the user) |
| `mysql` | `MYSQL_ROOT_PASSWORD` (required to initialize), `MYSQL_DATABASE`, `MYSQL_USER` with `MYSQL_PASSWORD` |

The variables are the image's even when `[templates.vars]` does not declare
them; the passwords are secret (see [templates](#configuration-templates)).

- **Once per volume.** The first run that gives one of the variables, with a
  writable volume on `data` that has no record of an initialization, boots
  the image once on its own, initializes the server, stops it gracefully and
  records it beside the volume's disk (`jerboa-init.json`). Then the run's VM
  starts. Later runs on the volume ignore the variables, with a notice.
  Seeding, formatting or restoring the volume's content removes the record.
  A run without a volume on `data` that gives the variables is refused: the
  initialization would be lost with the VM.
- **PostgreSQL.** The daemon logs in with the `[init]` account and runs
  `ALTER ROLE` or `CREATE ROLE ... SUPERUSER`, `CREATE DATABASE`, checks
  that the new account logs in, and, when the user is another one, takes the
  first account's password away. The password is sent as a SCRAM-SHA-256
  verifier made by the daemon: it never reaches the server, its log or its
  statement statistics. When the server rejects the `[init]` account's
  password, the data directory was initialized before (by hand, or with
  another password) and is left as it was; any other refusal (no
  `pg_hba.conf` entry, say) fails the run and records nothing.
- **MySQL.** The statements (`ALTER USER root`, `CREATE DATABASE`,
  `CREATE USER`, `GRANT`) are written to `/.jerboa/config/.init.sql` on the
  initialization boot's own configuration volume, and the image runs them
  with `mysqld --init-file=/.jerboa/config/.init.sql` before it listens. The
  run's VM gets an empty file. A volume without Jerboa's record is
  initialized even when it was changed by hand.
- **Exposure.** The initialization boot publishes the server's port only to
  the daemon, on `127.0.0.1` with a port of its own (on Linux the boot takes
  an address on the default network for that port to lead to). It runs while
  the daemon holds its lock on runs, for at most three minutes. A server
  that asks for md5 authentication is refused at once.

## Files Every Image Gets

Jerboa adds three files to an image when no package or project file is
already at that path:

- `/etc/resolv.conf`, pointing at the daemon's DNS server;
- `/etc/passwd` with root alone, `root:x:0:0:root:/root:/bin/nobash`, the
  same one ops puts in its images (root's home is the single `/home`
  directory the packages ship, when they ship one, as for `HOME` above);
- `/etc/group` with `root:x:0:`.

The kernel reads none of them. Programs do: Go's `os/user`, `getpwuid` to
find the home directory, a server started with `-u root`. Without them they
stop with errors such as `user: lookup userid 0` or `unknown user - 'root'`.

## Disk Space And Writable Paths

By default the image's file system has room for its contents plus a quarter
more and 64 MiB for what the program writes (temporary files, logs). A Burrow
file system does not grow with its disk, so if the program writes more than
that at runtime (a database, large caches), reserve room:

```toml
[build]
disk_size = "1G"    # boot disk size; the rest is free space
```

`burrow mkfs` then makes the file system at least that size, and `disk_size`
is recorded in the image as the smallest boot disk a VM of it gets. `jerboa push`
uploads only the 1 MiB chunks of the disk that hold data, so the free space
costs nothing to push or pull (see [Registry]({% link registry.md %})), and
the image sizes `jerboa build` and `jerboa images` print do not count it
either.

And every directory the program writes to must **exist in the image**:

```toml
[build]
dirs = ["/data", "/tmp/cache"]
```

A volume's mount point need not be in `dirs`: the kernel makes a missing
mount point, with the directories above it, when the VM boots.

## Preflight Checks

Before assembling the image, `jerboa build` statically verifies things that
would otherwise only fail at boot, inside the guest, with a cryptic message:

- the program is a 64-bit Linux ELF for a supported architecture
- if dynamically linked: its interpreter is present in the image at the exact
  path the binary requests, and the full closure of shared libraries
  (`DT_NEEDED`, followed recursively) resolves against the image contents
- the entrypoint script (node/python) is among the packed files

Errors abort the build with an explanation and a fix hint. Skip with
`--no-preflight` if you know better than the check.

When the image is written, `burrow mkfs` also reads the program's code for the
system calls it makes and `jerboa build` prints a warning for each one the
kernel does not have. The image is made all the same: a program may never
reach a call it links. A dynamically linked program's calls live in its C
library, which is not read, so the list holds calls the program certainly
makes, not every call it may make.

## Smoke Testing

`jerboa build . --name app --smoke` boots the image once right after building,
watches the serial output for about eight seconds for known failure signatures
(fork/exec attempts, missing libraries, OOM), then stops and removes the test
VM. It turns "the build succeeded but does it boot?" into part of the build.

## Volumes And Seeding

Everything inside the root image is **ephemeral** — it lives and dies with the
VM. For data that must survive `jerboa rm`, mount a **volume** (a separate Burrow
disk):

```sh
jerboa volume create data --size 1G
jerboa run app:latest -v data:/data
```

A fresh volume is empty. Mounting an empty volume over a path that has baked
data (e.g. the data directory of the `postgresql` package) *shadows* that
data — so the volume must be **seeded** once first. Create and seed in one
step:

```sh
jerboa volume create pgdata --size 1G \
  --seed-pkg postgresql:18.7 --pkg-source jerboa --src /var/lib/postgresql/data
jerboa run postgresql -v pgdata:/var/lib/postgresql/data --network pgnet -p 127.0.0.1:5432:5432
```

`--src /var/lib/postgresql/data` selects the in-package subtree whose
*contents* become the volume root; mounting the volume there restores them at
the same place.

A volume can also be seeded from a directory of the build machine, for files
a program reads where the volume is mounted — configuration, routes, a site —
so they change without building the image again:

```sh
jerboa volume create site --size 256M --from-dir ./public
jerboa run jerboa/nginx -v site:/etc/nginx/html:ro -p 8080:80
```

### Host folders

A folder of this machine reaches a VM in one of two ways.

**Live, as a Docker bind mount: `-v DIR:/path[:ro]`.**

```sh
jerboa run jerboa/nginx -v ./site:/etc/nginx/html:ro -p 8080:80
```

- **Live.** Nothing is copied. Every file operation of the guest goes to the
  folder on the host at the moment it is made (virtio-9p), so a file you
  edit on the host is served at once, and what the VM writes is in the
  folder at once. No restart.
- **Who writes.** The guest sees the files as its root's. What it creates
  belongs on the host to the user the daemon runs as (root, for a daemon
  run as root), with that user's own read and write access kept. A file the daemon's user cannot read or write cannot
  be read or written from the VM either.
- **Permissions.** `ro` refuses every change from the VM. Without it the VM
  may create, change and remove anything below the folder, and only there:
  the VM cannot leave the folder by `..` or by a symbolic link, whoever made
  the link. A link inside the folder is shown to the guest as a link, which
  it resolves in its own view, never on the host. FIFOs, sockets and devices
  in the folder are not opened.
- **Links the VM makes.** Without `ro`, the VM can also create symbolic links
  in the folder, pointing anywhere (`/etc/passwd`, `/`, `..`). The VM never
  follows them on the host, but a program of yours that reads the folder on
  the host does, as with a Docker bind mount: treat what a VM wrote into a
  shared folder as untrusted, share it `ro` when the VM only reads it, and
  use `:copy` when the VM should not write to the host at all.
- **Whose folder.** `DIR` is absolute or relative to where you run `jerboa`,
  and must be a directory. The daemon takes it only from a client on the
  same machine (a Unix socket), and only a folder that client's user owns
  (unless the client is root or the daemon's own user): it resolves links in
  the path once and shares the directory they lead to.
- **Needs** a Spark that shares folders (`"shared_folders": true` in `spark
  --capabilities`). Against an older daemon or Spark the run is refused,
  naming `:copy`, rather than started without the folder.
- A VM that shares folders cannot be snapshotted: what the guest holds open
  in the folder is the host's.

**A copy, made once: `-v DIR:/path:copy[,ro]`.**

```sh
jerboa run jerboa/nginx -v ./public:/etc/nginx/html:copy,ro -p 8080:80
```

- **A copy, made once.** The folder is copied when the VM is created. A file
  changed on the host afterwards is not seen in the VM, and what the VM
  writes stays in its volume, not in the folder. To pick up changes, remove
  the VM and run it again.
- **The VM's own.** The volume (`copy-` and a random suffix in `jerboa volume
  ls`) is removed with the VM: by `jerboa rm`, or by `--rm`. A restart keeps
  it. One a client left behind (interrupted between copying and the run) is
  removed when the daemon next starts.
- **What is copied.** The CLI reads the folder with your own permissions and
  streams it to the daemon, so it works with a daemon in a VM (macOS,
  Windows) or on another machine. Regular files and directories only: a link
  or a special file is refused, not followed. The volume is as large as the
  files plus 64 MiB.
- `ro` mounts it read-only; without it the program may write to its copy.
  Use a copy where the folder must not change, for a daemon on another
  machine, or for a VM you will snapshot.

## Importing From Docker Images

`jerboa pkg from-docker` turns a binary inside a Docker image into a local
package (requires Docker on the build machine). Each file is stored at its real
absolute path inside the container, so the binary's interpreter (`/lib64/…`) and
shared libraries (`/lib/…`) land where the ELF references them.

```sh
# redis starts through a shell script (docker-entrypoint.sh), so point --file at
# the real binary — a unikernel runs exactly one program, with no shell.
jerboa pkg from-docker redis:7.2 redis:7.2 --file /usr/local/bin/redis-server
jerboa build . --name redis
```

The build reads a `unikernel.toml` that names the package and the program to run
(`[program]` explicitly selects what the raw build will execute):

```toml
[build]
lang = "raw"
pkgs = ["redis:7.2"]
pkg_source = "jerboa"

[program]
path = "/usr/local/bin/redis-server"
```

Without `--file`, the binary is derived from the image's own `Entrypoint`/`Cmd`
and resolved on the container's `PATH`. The shared-library closure is read
directly from the image's exported filesystem (no `ldd`/`cat` inside the image),
so it works even on `scratch` or distroless images that ship no shell or
coreutils. Images that start through a shell script (the common
`docker-entrypoint.sh` pattern) cannot be derived automatically — there is no
shell in a unikernel — so pass `--file` with the real binary the script
eventually launches.

For platform variants, local sysroots and tested ARM64 examples, see
[Linux ARM64 packages on macOS]({% link packages-arm64.md %}).

## Scaffolding: `jerboa init`

```sh
jerboa init            # detects the language, writes a commented unikernel.toml
jerboa init --lang raw # template for package-driven builds
```

The generated file documents every field inline, including the pitfalls
described on this page.

## unikernel.toml Reference

```toml
[build]
lang = "go"              # go | node | python | rust | raw
entrypoint = "./cmd/api" # driver-specific entry (Go package path, node/python script)
args = []                # extra arguments for the build tool
run = ["npm run build"]  # shell commands before packaging (Dockerfile RUN analogue;
                         # these run on the BUILD machine, which has a shell — the guest does not)
pkgs = []                # packages to include (e.g. ["postgresql:18.7"])
pkg_source = "jerboa"    # "jerboa" (first-party, recommended) or "ops" (the default)
disk_size = "1G"         # minimum file system and boot disk size (free space for
                         # runtime writes); empty chunks are not pushed
include = ["server.js", "lib", "node_modules"]  # optional allowlist of project paths
                         # (node/python/raw); `jerboa build --size-report` shows what is left
dirs = ["/data"]         # empty directories to create (scratch paths)
install_scripts = false  # let npm run dependencies' install scripts (off by default)
sandbox = true           # confine build steps on the build machine (default true;
                         # false needs `jerboa build --allow-unsandboxed`)
network = false          # let `run` commands reach the network (off by default;
                         # true needs `jerboa build --allow-build-network`)

[program]
path = "/usr/local/bin/postgres"  # raw builds only: full in-image path of the program
args = ["-D", "/var/lib/postgresql/data/pgdata"]  # raw builds only: argv[1..]
                         # omit path and args to inherit Program/Args from
                         # the ops package's package.manifest
fork = 128               # any build: the kernel's fork capability, the most
                         # processes at once (0 or omitted: the program cannot fork)
user = "999:999"         # any build: UID:GID the program starts as (default 0:0)
cwd = "/srv"             # any build: directory it starts in (default /; made
                         # in the image when nothing else puts it there)

[env]                    # environment baked into the image (highest priority)
KEY = "value"

[templates]              # configuration files a run renders from -e / --env-file
files = ["/etc/app/app.conf"]  # absolute paths of regular files in the image

[templates.vars.APP_PORT]      # one table per variable ${APP_PORT}
default = "8080"         # value when the run gives none (or required = true)
secret = false           # true: never shown or kept, not in the environment
multiline = false        # true: the value may hold line breaks
pattern = "[0-9]{1,5}"   # RE2 regular expression the whole value must match
description = "Port the app listens on."

[init]                   # database initialization from the run's variables, once per volume
engine = "postgres"      # postgres | mysql
data = "/var/lib/postgresql/data"  # mount point of the data volume
port = 5432              # the server's port, in the guest
user = "postgres"        # postgres: the account the data directory was made with
password = "postgres"
database = "postgres"

[run]                    # defaults inherited by `jerboa run` (flag > [run] > built-in)
memory = "512M"
cpus = 1
ports = ["5432:5432"]    # applied when no -p is given (on Linux, without --network
                         # the VM joins the `default` network to publish them);
                         # always published on 127.0.0.1 (a bind address here is
                         # ignored); `-p` overrides them

[[stages]]               # optional multi-stage builds
name = "frontend"
lang = "node"
# copy_from = [{ stage = "...", src = "...", dst = "..." }]
```

## Next

- [Troubleshooting]({% link troubleshooting.md %}) — common errors, decoded
- [Getting Started]({% link getting-started.md %})
- [CLI Reference]({% link cli-reference.md %})
