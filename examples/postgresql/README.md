# PostgreSQL on Jerboa

Stock PostgreSQL, built from the upstream source into Jerboa's first-party
package index (`postgresql:19.0`, `18.7` and `17.12`, for linux/amd64 and
linux/arm64), with the defaults of the official Docker image.

```sh
jerboa build . --name postgresql
jerboa run postgresql --name pg -p 127.0.0.1:5432:5432
psql -h 127.0.0.1 -U postgres     # password: postgres
```

`-p 127.0.0.1:5432:5432` publishes the server on this machine only. Without
the address (`-p 5432:5432`) it listens on every interface of the host, and
anyone who can reach it can log in as the superuser with the password
everybody knows: change the password first (below), then publish it wider if
you need to.

| | |
|---|---|
| superuser | `postgres`, password `postgres` |
| database | `postgres` |
| port | 5432, listening on every address, `scram-sha-256` for every host |
| data directory | `/var/lib/postgresql/data/pgdata` |
| configuration | `postgresql.conf` and `pg_hba.conf` in the data directory |

## How it runs in a unikernel

- **Processes.** PostgreSQL forks a backend per connection. Jerboa's kernel
  has `fork` (without `exec`) as a capability an image asks for:
  `[program] fork = 128` is the most processes at once, the postmaster and its
  workers included. Raise it with `max_connections`.
- **No `initdb` in the guest.** `initdb` runs `postgres` as a child program,
  and the kernel has no `exec`. The package ships a data directory that
  `initdb` made when the package was built, on each architecture.
- **Root.** The guest has one program and no other user; the package's
  server is built without its refusal to run as root and without its check
  that the data directory is private to it (Jerboa images and volumes keep
  directories at 0755). Nothing else in PostgreSQL is changed.
- **No Unix socket.** Nothing else in the guest would use it:
  `unix_socket_directories = ''`. Connect over TCP.

## Changing the password, the user and the database

The official Docker image reads `POSTGRES_PASSWORD`, `POSTGRES_USER` and
`POSTGRES_DB` in its entry-point script, before the server starts. A
unikernel runs the server only, so `-e POSTGRES_PASSWORD=...` changes nothing.
Change them in SQL instead, on a persistent volume (below) so it stays:

```sh
psql -h 127.0.0.1 -U postgres -c "ALTER USER postgres PASSWORD 'a-long-secret'"
psql -h 127.0.0.1 -U postgres -c "CREATE USER app PASSWORD 'another-secret'"
psql -h 127.0.0.1 -U postgres -c "CREATE DATABASE app OWNER app"
```

Without a volume the root image's copy of the database is reset at each new
VM: the default password comes back with it.

## Keeping the data

Mount a volume on `/var/lib/postgresql/data`, seeded once with the package's
data directory (an empty volume would hide it):

```sh
jerboa volume create pgdata --size 2G \
  --seed-pkg postgresql:18.7 --pkg-source jerboa --src /var/lib/postgresql/data
jerboa run postgresql --name pg -v pgdata:/var/lib/postgresql/data -p 127.0.0.1:5432:5432
```

The volume now holds the cluster: the passwords and databases you change, and
everything written. `jerboa volume rm pgdata` and a new seeded volume start
from scratch.

Every copy of a package version's data directory is the same cluster to
PostgreSQL: it carries the database system identifier that `initdb` chose
when the package was built, so every installation of `postgresql:18.7`
reports the same one (`SELECT system_identifier FROM pg_control_system()`).
Nothing in a single server depends on it; it only tells streaming
replication and WAL archives which cluster they belong to. Do not point two
of these servers' WAL archives at the same place, and do not take a physical
replica of one server as proof it came from that server rather than another
installation. The SCRAM salt of the default password is shared the same way,
another reason to change it: the new password gets a salt of its own.

> **Stop with `jerboa stop`.** The kernel signals postgres, which checkpoints
> before the VM powers off. After `jerboa stop --force` or a crash postgres
> replays its write-ahead log at the next start: nothing committed is lost.

## Configuration

Server settings are arguments of the program, in `unikernel.toml`:

```toml
[program]
path = "/usr/local/bin/postgres"
args = ["-D", "/var/lib/postgresql/data/pgdata",
        "-c", "port=6543", "-c", "max_connections=200", "-c", "shared_buffers=256MB"]
fork = 256
```

Settings changed with `ALTER SYSTEM` are kept in the data directory
(`postgresql.auto.conf`), so on a volume they survive a new VM, and
`pg_hba.conf` is in the data directory too. A whole `postgresql.conf` of your
own can be copied in at build time: put it next to `unikernel.toml` and add
`"-c", "config_file=/postgresql.conf"` to the arguments.

The version is the package's: `pkgs = ["postgresql:17.12"]` builds
PostgreSQL 17. A data directory only opens with the major version that made
it; seed a new volume for another one.

## The ops package

`eyberg/postgresql:11.3.0` from the ops ecosystem (`pkg_source = "ops"`) is
an old threaded fork of PostgreSQL 11 whose data directory belongs to a
superuser named `eyberg`, with no password, and trusts only localhost. It
still builds, but it is not maintained and gets no security fixes: use the
first-party package.
