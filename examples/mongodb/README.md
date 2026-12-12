# MongoDB on Jerboa

MongoDB Community Server from Jerboa's first-party package index
(`mongodb:8.0.40`): MongoDB's own build of `mongod` for Ubuntu 24.04, with the
defaults of the official Docker image.

```sh
jerboa build . --name mongodb
jerboa run mongodb --name mongo -p 27017:27017
mongosh mongodb://127.0.0.1:27017
```

| | |
|---|---|
| port | 27017, on every address |
| data directory | `/data/db` |
| authentication | none, as the official image without `MONGO_INITDB_ROOT_USERNAME` |

**Hardware.** MongoDB's builds need AVX on x86-64 and ARMv8.2-A on ARM64:
they do not start on a Raspberry Pi 4 or older, nor on a CPU without AVX.

**CPUs.** `mongod`'s allocator reads the CPUs the machine could have from
`/sys/devices/system/cpu/possible`, and the Jerboa kernel has no sysfs: the
package carries that file, listing 64 CPUs, so a VM of more than 64 vCPUs is
not supported.

**License.** MongoDB Community Server is under the Server Side Public License
(SSPL), which is not an open source license: offering MongoDB to others as a
service has obligations of its own. Read it before you do.

## Keeping the data

`mongod` initializes an empty data directory itself, so an empty volume is
enough:

```sh
jerboa volume create mongodata --size 2G
jerboa run mongodb --name mongo -v mongodata:/data/db -p 27017:27017
```

## Users and authentication

The official image creates a root user from `MONGO_INITDB_ROOT_USERNAME` and
`MONGO_INITDB_ROOT_PASSWORD` in its entry-point script; a unikernel runs
`mongod` only. With a volume, create the user once, then turn authentication
on:

```sh
mongosh mongodb://127.0.0.1:27017/admin --eval \
  'db.createUser({user: "root", pwd: "a-long-secret", roles: ["root"]})'
```

and add `"--auth"` to `[program] args` in `unikernel.toml`, then build again.
Until then, keep the port on 127.0.0.1 or a private Jerboa network.

## Configuration

Options are arguments of the program (`[program] args`), or a configuration
file copied in at build time: put `mongod.conf` next to `unikernel.toml` and
use `args = ["--config", "/mongod.conf"]`.
