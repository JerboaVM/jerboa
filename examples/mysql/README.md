# MySQL on Jerboa

MySQL 8.4 LTS on top of the official `jerboa/mysql` image (`linux/amd64` and
`linux/arm64`). Run `jerboa/mysql:8.4` directly or customize it with `from`.

```sh
jerboa run jerboa/mysql:8.4 --name mysql -p 127.0.0.1:3306:3306
mysql -h 127.0.0.1 -u root -p     # password: root
```

`-p 127.0.0.1:3306:3306` publishes the server on this machine only. Change the
default password before publishing on non-loopback interfaces.

| | |
|---|---|
| account | `root@'%'`, password `root` |
| ports | 3306, and 33060 for the X protocol |
| data directory | `/var/lib/mysql` |
| configuration | `/etc/my.cnf`, then every file in `/etc/mysql/conf.d/` |

## Keeping the data

Mount a volume on `/var/lib/mysql`, seeded once from the image's initialized
data directory:

```sh
jerboa volume create mysqldata --size 2G \
  --seed-image jerboa/mysql:8.4 --src /var/lib/mysql
jerboa run jerboa/mysql:8.4 --name mysql -v mysqldata:/var/lib/mysql -p 127.0.0.1:3306:3306
```

## Custom configuration

Copy extra `.cnf` files into `/etc/mysql/conf.d/` with `[[copy]]`:

```toml
from = "jerboa/mysql:8.4"

[[copy]]
src = "tuning.cnf"
dst = "/etc/mysql/conf.d/tuning.cnf"
```
