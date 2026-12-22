# PostgreSQL on Jerboa

PostgreSQL on top of the official `jerboa/postgres` image (`linux/amd64` and
`linux/arm64`). You can run `jerboa/postgres` directly or build a customized
image on top of it with `from = "jerboa/postgres:18"`.

```sh
jerboa run jerboa/postgres:18 --name pg -p 127.0.0.1:5432:5432
psql -h 127.0.0.1 -U postgres     # password: postgres
```

`-p 127.0.0.1:5432:5432` publishes the server on this machine only. Change the
default password before publishing on non-loopback interfaces.

| | |
|---|---|
| superuser | `postgres`, password `postgres` |
| database | `postgres` |
| port | 5432, listening on every address, `scram-sha-256` for every host |
| data directory | `/var/lib/postgresql/data/pgdata` |
| configuration | `postgresql.conf` and `pg_hba.conf` in the data directory |

## Keeping the data

Mount a volume on `/var/lib/postgresql/data`, seeded once from the official
image's initialized data directory:

```sh
jerboa volume create pgdata --size 2G \
  --seed-image jerboa/postgres:18 --src /var/lib/postgresql/data
jerboa run jerboa/postgres:18 --name pg -v pgdata:/var/lib/postgresql/data -p 127.0.0.1:5432:5432
```

## Custom configuration

Build your own image on top of `jerboa/postgres:18`:

```toml
from = "jerboa/postgres:18"

[program]
args = ["-D", "/var/lib/postgresql/data/pgdata",
        "-c", "port=6543", "-c", "max_connections=200", "-c", "shared_buffers=256MB"]
fork = 256
```

To bake in your own `postgresql.conf`, add a `[[copy]]` rule and pass
`"-c", "config_file=/etc/postgresql.conf"` in `[program] args`.
