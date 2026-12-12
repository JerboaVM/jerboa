# flask-postgres

A two-service Jerboa compose stack:

- **db** — PostgreSQL 18 running as a unikernel (from the first-party `postgresql` package, see `../postgresql`)
- **web** — a Flask app that reads rows from PostgreSQL and renders them as an
  HTML table

Both services join the `app` network and reach each other by service name
over the daemon's guest DNS: the web app connects to PostgreSQL at host `db`
(`PGHOST=db` in `stack.yaml`).

## Build the images

```bash
# PostgreSQL (raw build from the first-party package — see examples/postgresql)
jerboa build ../postgresql --name postgresql

# Flask front-end (python build; requirements.txt is pip-installed into the image)
jerboa build . --name flask-postgres --pkg-source ops --port 8080
```

## Run the stack

```bash
jerboa compose up stack.yaml
jerboa compose ps stack.yaml
```

Then open <http://localhost:8080>. On the first request the app creates a
`people` table in the `postgres` database and seeds a few rows, then renders
them. If PostgreSQL is still booting you'll get a "Database not ready" page —
just refresh.

Teardown:

```bash
jerboa compose down stack.yaml
```

## Connection details

- **User `postgres`, password `postgres`**: the `postgresql` package's data
  directory was made by `initdb` with the official Docker image's defaults
  (`PGUSER=postgres`, `PGPASSWORD=postgres` in `stack.yaml`). Every host
  authenticates with `scram-sha-256`. Change the password in SQL (see
  `../postgresql/README.md`) and in `stack.yaml`.

## Restarting postgres

The unikernel's root filesystem is ephemeral: guest writes are discarded when
the VM is removed, so each new VM starts from the data directory the package
ships. Rows created at runtime do not survive it (the app re-seeds them on
first request). For durable data, mount a volume seeded from the package at
`/var/lib/postgresql/data` — see `../postgresql/README.md`.

## How it fits together

- `main.py` — Flask app using `pg8000` (a pure-Python driver, no native
  extensions to compile for the guest).
- `requirements.txt` — `flask` + `pg8000`.
- `unikernel.toml` — `lang = "python"`, default memory/port for the web VM.
- `stack.yaml` — the compose definition.
