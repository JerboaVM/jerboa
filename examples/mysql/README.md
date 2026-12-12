# MySQL on Jerboa

MySQL 8.4 LTS from Jerboa's first-party package index (`mysql:8.4.11`, for
linux/amd64 and linux/arm64): Oracle's own generic Linux build, with the
defaults of the official Docker image.

```sh
jerboa build . --name mysql
jerboa run mysql --name mysql -p 127.0.0.1:3306:3306
mysql -h 127.0.0.1 -u root -p     # password: root
```

`-p 127.0.0.1:3306:3306` publishes the server on this machine only. Without
the address (`-p 3306:3306`) it listens on every interface of the host, and
anyone who can reach it can log in as `root` with the password everybody
knows: change the password first (below), then publish it wider if you need
to.

| | |
|---|---|
| account | `root@'%'`, password `root` |
| ports | 3306, and 33060 for the X protocol |
| data directory | `/var/lib/mysql` |
| configuration | `/etc/my.cnf`, then every file in `/etc/mysql/conf.d/` |

## How it runs in a unikernel

- **Initialized at build time.** `mysqld --initialize` is a server run of
  its own, separate from the one that serves; the guest runs one program.
  The package ships the data directory it made, without the server's UUID
  and TLS certificates: each server makes its own at first start, as each
  Docker container does.
- **Root.** The guest has one program and no other user: `user=root` in
  `my.cnf`.
- **InnoDB I/O.** Linux native AIO is not in the kernel:
  `innodb-use-native-aio=OFF`, and InnoDB's own I/O threads do the work.

## Changing the password and adding users

The official Docker image reads `MYSQL_ROOT_PASSWORD`, `MYSQL_DATABASE`,
`MYSQL_USER` and `MYSQL_PASSWORD` in its entry-point script, before the
server starts. A unikernel runs the server only, so `-e` changes nothing.
Change them in SQL, on a persistent volume (below) so it stays:

```sql
ALTER USER 'root'@'%' IDENTIFIED BY 'a-long-secret';
ALTER USER 'root'@'localhost' IDENTIFIED BY 'a-long-secret';
CREATE DATABASE app;
CREATE USER 'app'@'%' IDENTIFIED BY 'another-secret';
GRANT ALL ON app.* TO 'app'@'%';
```

Or at build time, for every VM of the image: a file in `/etc/mysql/conf.d/`
can name an `init-file` of SQL that the server runs at each start.

## Keeping the data

Mount a volume on `/var/lib/mysql`, seeded once with the package's data
directory (an empty volume would hide it):

```sh
jerboa volume create mysqldata --size 2G \
  --seed-pkg mysql:8.4.11 --pkg-source jerboa --src /var/lib/mysql
jerboa run mysql --name mysql -v mysqldata:/var/lib/mysql -p 127.0.0.1:3306:3306
```

## Configuration

Copy files into `/etc/mysql/conf.d/` at build time: put them under
`etc/mysql/conf.d/` next to `unikernel.toml`, for example
`etc/mysql/conf.d/tuning.cnf`:

```ini
[mysqld]
max_connections = 500
innodb_buffer_pool_size = 512M
```

Arguments in `[program] args` override the files (`--port=3307`,
`--max-connections=500`).

## The ops package

`eyberg/mysql:5.7.29` from the ops ecosystem (`pkg_source = "ops"`) is MySQL
5.7, out of support since October 2023. It still builds, but use the
first-party package.
