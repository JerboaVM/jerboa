# Changelog

What changed in each version of Jerboa (the `jerboa` CLI, the `jerboad`
daemon and the Spark hypervisor and Rust kernel they ship with), written for
people who use it.

The format follows
[Keep a Changelog 1.1.0](https://keepachangelog.com/en/1.1.0/). Each version
leads with the changes that can affect an existing setup and what to do about
them. Numbers such as (#396) are pull requests of
[JerboaVM/jerboa](https://github.com/JerboaVM/jerboa/pulls?q=is%3Apr+is%3Amerged).
Dates are the UTC day a version was published on the signed stable channel,
`https://releases.jerboa.dev`; [`docs/releases/`](docs/releases/) holds the
validation evidence of each one.

Jerboa restarted at 0.1.0. The versions before it (up to 0.64.0) ran the C
kernel on QEMU and Firecracker, and nothing they installed or built is
upgraded in place: their history is in the git history of this file.

## [Unreleased]

### Added

- **Build images on top of another image with `from` and `[[copy]]`.**
  `unikernel.toml` now accepts a top-level `from = "<image>"` field and
  `[[copy]]` rules (`src`, `dst`), and `jerboa build` accepts `--from`,
  `--verify`, and `--identity`. Builds inherit the base image's filesystem,
  program, arguments, environment, user, working directory, fork limit,
  memory, CPUs, ports and minimum disk size, letting the project override any
  of them, and record the base image in the manifest and CycloneDX SBOM.
- **Import Docker images directly as Jerboa images with `jerboa import`.**
  `jerboa import <docker-image> --name <name>[:<tag>]` extracts the program
  ELF binary and its shared-library closure from a Docker image and builds a
  runnable Jerboa image directly in the daemon's store, recording Docker
  provenance in the CycloneDX SBOM.
- **Seed volumes directly from Jerboa images.**
  `jerboa volume create <name> --seed-image <image> [--src <path>]` and
  `jerboa volume seed <name> --image <image> [--src <path>]` populate a
  volume from an image (or an in-image subtree) while preserving per-file
  UID/GID ownership and POSIX modes.
- **SBOM component metadata for raw images (`[program] name` and `version`).**
  `unikernel.toml` now accepts optional `[program] name` and `[program] version`
  fields so raw images built with `[[copy]]` emit versioned CycloneDX SBOM
  components scannable by vulnerability scanners without package references.
- **Supported base runtime and MongoDB build recipes.**
  Added build recipes for Node.js (24.24.0, 22.24.0), Python (3.14.11, 3.13.18,
  3.12.16), Ruby (3.4.13, 3.3.14 with staged stdlib), PHP (8.4.29, 8.3.38 CLI
  with core web/data extensions, replacing the old `--enable-maintainer-zts`
  minimal build), and MongoDB Community Server (9.0.9, 8.3.18; redistributed
  under SSPL-1.0 with upstream license notices preserved).

### Changed

- **Rust kernel and `burrow` bumped to 0.2.1 (`rust-kernel.lock`).**
  Ships `burrow export` and `burrow mkfs --from-tar` (POSIX PAX/USTAR tar
  export and import), preserving per-file UID/GID ownership, modes, symlinks
  and hard links identically across Linux, macOS and Windows.
- **The benchmark scripts name Spark in their options.**
  `scripts/benchmark-compare.py` takes `--base-spark` and `--new-spark`, and
  `scripts/benchmark-regressions.py` takes `--spark`, instead of the
  `firecracker` names. The hash in `results.json` is now `spark_sha256`;
  earlier result files still compare.

### Removed

- **Removed `jerboa pkg`, the `ops` catalog, and package flags/keys.**
  Jerboa now works exclusively with images: `jerboa pkg` (all 8 subcommands),
  `build --pkg` / `--pkg-source`, `[build] pkgs` / `pkg_source`,
  `volume create --seed-pkg`, and `volume seed --pkg` have been removed.
  Invoking any removed command, flag, or `unikernel.toml` key fails cleanly
  with a migration message pointing to its image-based replacement
  (`from` / `--from`, `jerboa import`, `lang = "raw"` + `[[copy]]`,
  `--seed-image` / `--image`). Node and Python builds without an explicit
  `from` now default to `jerboa/node:<version>` (default `22`) and
  `jerboa/python:<version>` (default `3.12`), pulling the base image from the
  registry when not already cached locally (pre-pull with `jerboa pull` for
  offline builds). All examples under `examples/` have been migrated to images.
- **Legacy `ruby:3.2.2` and `php:8.3.0` recipes from `scripts/release/packages.json`.**
  Replaced by `ruby:3.4.13`/`3.3.14` (with staged stdlib) and
  `php:8.4.29`/`8.3.38` (with core web/data extensions); existing published
  `ruby:3.2.2` and `php:8.3.0` archives remain immutable in the release index.

### Fixed

- **A program that wrote a lot of data no longer ends as a failure when its
  disk is slow (Linux).** After the program exits, Spark flushes the VM's
  disks. When that took more than about two seconds, the daemon took the VM
  for dead and killed it during the flush: `jerboa run --attach` returned 1
  with `the VMM or its network helper ended unexpectedly`, although the
  program had succeeded, and `--restart on-failure` could run it again. The
  daemon now waits for the flush. This needs Spark 0.3.1 or newer, which ends
  the VM itself when its network helper dies.

## [0.1.5] - 2026-12-21

### Added

- **`jerboa rmi` takes several images,** as `rm`, `network rm` and
  `volume rm` do: one that fails does not stop the others, each failure is
  printed on its own line, and the command fails when any did.
- **Compose accepts `environment:` as a mapping** (`PORT: 8080`), as Docker
  Compose does, with string, number, boolean and null values, and
  `depends_on:` in its long form (`db: {condition: service_started}`). A
  variable without a value is left unset: the host's environment is not
  passed to compose services.

### Changed

- **Spark 0.3.2.** The release ships Spark 0.3.2 (`spark.lock`). On Linux, a
  VM running while an update replaces Spark's file keeps working on the build
  it started with: snapshots, a restart of its VMM, and user networking no
  longer fail with `…/spark (deleted): No such file or directory`. On macOS
  the build a snapshot records is the one that took it. VMs started by an
  earlier Spark keep its behaviour: restart one to snapshot it after the
  update. A snapshot records the Spark build that took it, so snapshots
  taken with Spark 0.3.1 cannot be restored after the update (`the snapshot
  was taken with a different Spark build`).

### Fixed

- **`jerboa logs` starts at a line once a VM has printed more than 4 MiB.**
  The daemon dropped its oldest console output by bytes, so the log of a
  VM past 4 MiB began with the end of a line (after a daemon restart too,
  as soon as the guest printed a little more). It now drops whole lines; a
  line longer than 32 KiB can still be cut.
- **`jerboa logs -f` goes on printing once the 4 MiB are full.** It stopped
  showing new output of a VM that had printed more than the daemon keeps.
- **`jerboa logs -f` goes on across a restart of the daemon.** It ended with
  `logs: decode response: EOF` (or `broken pipe`) as soon as the daemon
  restarted (`jerboa daemon restart`, `systemctl restart`, a daemon killed
  and started again). It now waits up to 60 seconds for the daemon to answer
  again and goes on after what it printed: what the guest printed while no
  daemon ran, the note of the restart and what follows, each line once, also
  when the lines are all the same. The daemon that takes a running VM over
  now counts its log as the previous one did, from a small file it keeps
  next to the VM's console file. A VM the new daemon no longer knows, or a
  daemon that does not come back, ends `logs -f` with an error that says so.
- **The note of a daemon restart no longer splits a line of the guest's.**
  `[jerboa] the daemon restarted at … and took over this running VM` waits
  for the end of the line the guest was printing (2 seconds at most) instead
  of cutting it in two.
- **An error about Spark's temporary directory names it.** With a runtime
  directory (the Linux service), a problem with `<runtime-dir>/spark` was
  reported as one with the runtime directory; it now says `the temp dir for
  Spark` and its path.
- **A daemon that stops no longer leaves a VM recorded as `stopping`
  (macOS and Linux).** `jerboa daemon stop`, a SIGTERM, quitting Jerboa
  Desktop or `systemctl stop jerboad` could exit while it was still writing
  the stopped state of the last VM it stopped: that VM was left recorded as
  `stopping`, with an empty `.state.json.tmp-*` file in its directory, and
  the next daemon took it for a VM whose VMM had died while no daemon ran:
  it logged `restore: marking vm as stopped (daemon restart)`, and `jerboa
  inspect` showed `daemon_recovered: true` (`jerboa ps` showed `stopped`).
  The daemon now exits only once every VM it stopped is recorded stopped
  (and a `--rm` VM is removed), and a daemon that starts removes the
  temporary files that interrupted writes left in its VM records.
- **A compose field of the wrong type is named in the error.** A service's
  `environment:` written as a mapping failed with `decode service networks:
  … cannot unmarshal !!map into []string`, blaming `networks`; a decoding
  error now names the service and the field (`service "api": field "ports":
  …`).
- **Docs:** the PostgreSQL recipe in Getting Started pulls `jerboa/postgres`
  and sets `POSTGRES_PASSWORD`, as the image's README does, instead of
  running a local `postgresql` image that does not exist; `jerboa stop` says
  that it returns once a `--rm` VM has been removed, waiting at most 10
  seconds.

## [0.1.4] - 2026-12-20

### Changed

- **Stopping the daemon stops its VMs; restarting it keeps them (macOS and
  Linux).** `jerboa daemon stop`, quitting Jerboa Desktop, `systemctl stop
  jerboad` (and `disable --now`, a host shutdown, `install.sh --uninstall`)
  make the daemon stop its running VMs before it exits, as `jerboa stop`
  does, all at once: each guest is asked to power down, its program gets
  `SIGTERM` and is killed if it has not exited 10 seconds later, a VM that
  has not powered off after 40 seconds is ended, and `--rm` VMs are
  removed. `jerboa daemon restart`, `systemctl
  restart jerboad`, an upgrade with `install.sh` (macOS now upgrades with a
  `daemon restart` after installing, instead of a stop before) and a crash of
  the daemon (`kill -9`, the OOM killer, a panic) leave them running, and the
  new daemon takes them over. On macOS they used to end with the daemon in
  every case, also when it crashed, because launchd ended Spark with the
  daemon's process group: Spark now runs in a process group of its own, and
  the launchd job gets 90 seconds (`ExitTimeOut`) to stop the VMs. A daemon
  that restarts asks for this with `Daemon.Shutdown` and `keep_vms` (reported
  by `Daemon.Version` as `keep_vms`); under systemd the daemon tells a
  restart from a stop by the job systemd runs for its unit, and stops the
  VMs when it cannot tell. With an older daemon (0.1.3) `daemon restart`
  still ends its VMs, and says so; an older CLI's `daemon restart` makes a
  new daemon stop them. Windows is unchanged: the VMs end with a daemon that
  stops or restarts.
- **Linux: running VMs outlive the daemon's process.** The service
  `install.sh` writes now ends only `jerboad` (`KillMode=process`): on a
  restart, an upgrade or a crash each VM's Spark keeps running and the next
  daemon takes it over, with its console, `logs`, published ports, health
  check, `stats` and `--rm`. While no daemon runs, a VM's network is
  down (the switch is part of the daemon) and Spark reconnects when the next
  one starts. Sockets and consoles move from the daemon's private `/tmp` to
  `/run/jerboa` (`0700`, kept across restarts), with the new `jerboad
  --runtime-dir`. VMs with `--cpu-shares` or `--memory-max` cannot outlive
  it, because systemd could not start the next daemon in a cgroup that
  enables controllers for them: a daemon that restarts stops them in order,
  and after a crash they get 45 seconds to shut down once the daemon has
  exited (`jerboad --release-service-cgroup`, the service's `ExecStopPost=`).
  Upgrading from 0.1.3 or earlier stops the running VMs once, as before, and
  `install.sh --uninstall` stops the VMs still running and removes
  `/run/jerboa`. Going back to 0.1.3 or earlier with VMs running leaves them
  orphaned (the older daemon does not find them and its installer does not
  stop them): stop them first, with `jerboa stop` or `sudo systemctl stop
  jerboad`.

### Fixed

- **Linux: a snapshot of a VM a restarted daemon took over works.** Spark
  kept a VM's working directory (`spark-<pid>-*`, where a snapshot is
  captured) in the service's private `/tmp`, which systemd removes when the
  daemon stops: after `systemctl restart`, an upgrade or a crash of the
  daemon, `jerboa snapshot create` of a VM that kept running failed with
  `…/spark-<pid>-…/snapshot: No such file or directory`. With
  `--runtime-dir` the daemon now gives Spark `<runtime-dir>/spark` as its
  `TMPDIR` (`/run/jerboa/spark`, `0700`), which is kept with the VM, and
  removes a killed Spark's directory there too. A VM started by the 0.1.4
  release candidate keeps the old place: stop it and start it again before
  taking a snapshot of it.
- **`jerboa stop` of a `--rm` VM returns once the VM is removed,** so a
  `jerboa run --rm --name <same name>` right after it no longer fails now and
  then with `vm name "…" is already in use`. The removal followed the stop
  a moment later, on every platform.
- **`jerboa daemon restart` on macOS no longer fails half the time.**
  `launchctl bootout` returns as soon as launchd has sent the daemon SIGTERM,
  while its job is still registered, so the start half of `restart` (or a
  `daemon start` right after `daemon stop`) could find it, fail with
  `replace native service: … Boot-out failed: 3: No such process` and leave
  the daemon stopped. `stop` and `start` now wait until launchd has
  forgotten the job (at most 30 seconds, with an error that names the job if
  it does not go), and a bootout that finds the job already exiting counts as
  done.
- **`jerboa images` given an unknown command fails** (exit 1) instead of
  listing the images with exit 0: `jerboa images frobnicate`, or a typo such
  as `jerboa images sbon redis`, which now suggests `sbom`. `jerboa images`
  alone and its flags still list them.
- **`jerboa rmi` of an image that does not exist says so plainly:**
  `rmi: image "nosuch" not found`, as other missing names are reported,
  instead of `image store remove: nosuch not found`.
- **`jerboa run --verify` explains a registry name that points at something
  else.** When the server the image's name points to answers with an HTTP
  error that is not a Jerboa registry's (`localhost:5000` on a Mac is
  AirPlay, which answers 403), the error says so and what to do, as it
  already did when nothing answers, instead of
  `registry: HTTP: Forbidden (HTTP 403)`.
- **`jerboa logs` of a VM a restarted daemon took over starts at the
  beginning of a line,** and the line saying when the daemon took it over is
  a line of its own even when the guest was in the middle of one. Before,
  a long console was read from its last 4 MiB by bytes.
- **A VM stopped with `--force`, or whose Spark was killed, leaves no
  `spark-<pid>-*` directory in the daemon's temporary directory** (macOS and
  Linux): the daemon removes it once it sees Spark gone, instead of leaving
  it, with the VM's Spark configuration, until the next Spark started. Only
  that Spark's own private directory is removed, never another process's or
  another user's.
- **`run --attach --rm` interrupted twice.** The second Ctrl-C now leaves
  with status 130 (143 after SIGTERM) and `left <vm>: the daemon stops it and
  removes it`, instead of status 1 and the error of the console stream it cut
  short. Without `--rm`, Ctrl-C says the VM keeps running.
- **`run --attach --rm` whose command dies before it attaches.** The daemon
  now stops and removes the VM when the command goes away while the VM boots
  or before it attaches to the console; until now such a VM went on running.
  It needs this CLI and daemon: an older CLI, or a 0.1.3 daemon, behaves as
  before.
- **`stop --force` returns with the VM stopped.** On Linux, `stop --force`
  (and a stop whose guest outlived the grace) returned while the VM was still
  `stopping`, and a `jerboa rm` right after it failed with `vm is stopping,
  must be stopped first`. `stop` now returns once the VM is `stopped`.

## [0.1.3] - 2026-12-19

### Changed

- **Spark 0.3.1.** The release ships Spark 0.3.1 (`spark.lock`), which bounds
  a VM's console file while no daemon reads it (16 MiB, then its last 4 MiB),
  no longer prints `link down` when a requested stop closes a VM's network,
  ends a VM whose network is lost, and removes the temporary directories of
  VMs that were killed.
- **`jerboa run --attach --rm` stops its VM when the command goes away.**
  Ctrl-C or SIGTERM now asks the daemon to stop the VM (a second Ctrl-C
  leaves at once), and a command that dies without a word (killed, its
  connection cut, its output pipe closed as in `| head`) has its VM stopped
  by the daemon. The stop is the usual one, power-down and then a kill after
  the grace period, and `--rm` then removes the VM. Before, the VM went on
  running until someone stopped it. Without `--rm`, leaving an attach still
  leaves the VM running.
- **Ready for Spark bounding the console file.** The daemon holds a shared
  lock on a console file while it follows it, opens the VMM's end so that it
  can be read too, and reads a file again from its start when Spark has
  rewritten it. With Spark 0.3.1, a console that grows while no daemon runs
  is cut to its last 4 MiB past 16 MiB, after a line saying how much was
  dropped; Spark 0.3.0 keeps working as before.

- **Image names given now must be lowercase**, as registries require:
  `jerboa build --name MyImage` and `jerboa tag web MyImage:latest` are refused
  with the lowercase spelling to use. The name `jerboa build` takes from the
  binary's file name is lowercased. Images already stored under a name with
  capitals keep working.
- **`--restart never:N` is refused**: `never` takes no max-retries
  (`on-failure:N` and `always:N` do). `jerboa run` refuses it, and an invalid
  environment variable name (`-e api-key=x`), before it asks the daemon for
  anything.
- **`jerboa network rm` and `jerboa volume rm` take several names**, as
  `jerboa rm` does: one that cannot be removed is reported, the others are
  still removed, and the command then fails.
- **A command group given an unknown command fails** (exit 1) instead of
  printing its help with exit 0: `jerboa completion tcsh`,
  `jerboa network remov`.
- **No notice for every `-e` of an image without configuration variables.**
  An image with no `[templates]` and no `[init]` is configured through its
  environment only, so `jerboa run -e` no longer prints a notice for it.
  An image that declares variables still names the ones it does not declare.
- **`jerboa inspect` hides the password of a URL in any variable's value**
  (`DATABASE_URL=postgres://app:****@db/app`), not only the values of
  variables whose name says they are a credential.
- **A VM's console survives a daemon restart.** Spark writes the console to a
  file in the daemon's private runtime directory, which the daemon follows. A
  VM that keeps running while the daemon restarts keeps its `jerboa logs`:
  what it printed before, and while no daemon ran (up to the last 4 MiB), a
  line saying when the new daemon took it over, and what it prints
  afterwards. A VM that ended while no daemon ran shows what it printed last.
  VMs started by 0.1.2 or earlier still lose their console on a restart.
- **The console of a stopped VM says so.** When `jerboa stop` (with or
  without `--force`) ends the program, its console ends with
  `[jerboa] stopped on request`.

### Fixed

- **A snapshot restore cut short by a daemon crash leaves no console file.**
  When the daemon restarts and rolls such a restore back, what the guest
  printed goes into the VM's log and its console file is removed from the
  daemon's runtime directory, as for any VM that ended while no daemon ran.
- **`jerboa images sbom` shows the SBOM of a signed image you pulled.** The
  pull verifies the SBOM its publisher signed and now keeps it with the
  image; an image pulled unsigned still has none, and the message says so.
- **`jerboa rmi` and `jerboa run` no longer race.** An image a VM is starting
  on can no longer be removed between the in-use check and the removal.
- **`jerboa pkg load` runs its image by name**, so `jerboa ps` shows
  `name:version` instead of the disk digest.
- **`jerboa pkg remove` finds packages without `--source`.** A name that
  `pkg list` shows under JERBOA PACKAGES is removed from there (it used to
  be looked up as an ops package and fail), and the message says which
  platform was removed.
- **`jerboa pkg get` and `pkg create` print no raw log lines**
  (`… INFO package downloaded …`), only their own message.
- **`jerboa pkg from-docker` explains a Docker CLI that cannot reach its
  daemon** with current Docker versions too ("failed to connect to the docker
  API"): set `DOCKER_CONFIG` or `DOCKER_HOST` when HOME is not yours. Every
  failed Docker call now shows what Docker printed.
- Clearer errors: a published port another program holds on Linux says
  `host port …/tcp is already in use by another VM or program`, as on macOS;
  a `pattern` that does not compile quotes the pattern as written;
  `run --verify enforce` of an image whose name points at a registry that does
  not answer (a `localhost:5000/…` tag) says so instead of a bare dial error;
  `exec` of a missing VM, an invalid environment variable name, a VM outside
  the host's CPU and memory bounds, a program that exits with an error code,
  `rmi ""`, a reserved IP already in use and an invalid volume size are worded
  without internal names, and without the same step twice. A wrong number of
  arguments no longer suggests that a flag takes one value when no flag was
  given one.
- `jerboa logs` and `run --attach` no longer show the "unimplemented system
  call" hint after `jerboa stop` of a program that does not handle SIGTERM
  (`jk: exit 143`, or 137 after `--force`): the stop is not a failure.
- `run --rm` is honoured by a daemon that restarted in between: a VM it takes
  over is removed when it stops, and one that stopped while no daemon ran is
  removed when the daemon starts.
- `snapshot restore` refuses a VM that is not stopped, or a snapshot that does
  not exist, before printing `Restoring…`.
- `run --attach` and `logs` no longer print a color sequence split across two
  reads of the console as text (`red[0m`).
- `exec --help` and the CLI reference no longer say the VM keeps running
  whatever the program does with a signal: a signal the program does not
  handle (SIGHUP, SIGUSR1, SIGUSR2 and most others) ends it, and the VM stops.
  The example no longer sends SIGUSR1 to a server that it ends.

## [0.1.2] - 2026-12-16

### Changed

- **`jerboa exec --signal` passes the signal to the program.** SIGHUP,
  SIGUSR1, SIGUSR2 and every other signal reach the program in the VM, which
  keeps running (a reload no longer stops it). SIGTERM and SIGINT still stop
  the VM in order and SIGKILL kills it. Numbers are now the guest's (Linux)
  numbers on every host, from 1 to 64: on macOS `10` is SIGUSR1, as the
  program sees it, not the host's SIGBUS. Any other number, an unknown name
  and a VM that is not running are errors (exit 1) instead of a silent stop
  or success.
- **`--restart` restarts the VM under its own ID.** A VM restarted by its
  restart policy keeps its ID, name, console log and compose project, as a
  container does, instead of coming back as a new VM with another ID.
- **`jerboa stats --watch` refuses an interval under a second** (`-i 0s`,
  `-i 500ms`) instead of quietly using one second.

- **One address for the installer.** `https://releases.jerboa.dev/install.sh`
  now redirects to `https://jerboa.dev/install.sh`, the copy checked against
  the release's signed inventory. Both commands keep working.
- **Spark 0.3.0.** The release ships Spark 0.3.0 (`spark.lock`), which
  shares host folders live (`shared_folders`) and writes out a guest's last
  console output when its VM ends.
- **One spelling for each registry.** A registry in an image reference or a
  rule of `~/.jerboa/policy.json` is read in a single canonical form:
  lowercase, without a trailing dot and without the `:443` port, so every
  spelling of a registry is held to the same signing rules and remembered
  signers. A port written with leading zeros, out of range or followed by
  anything else is refused instead of read as another registry. **An
  existing rule in `policy.json` with such a registry now makes the policy
  fail to load**, and every pull and `jerboa registry verify` fails until it
  is fixed; the error names the file and the rule. Write the registry as
  `host` or `host:port` with the port in plain decimal (`localhost:8787`,
  not `localhost:08787`).
- **Remembered signers survive concurrent pulls.** `~/.jerboa/signers.json`
  is now read, changed and written under a lock (`signers.json.lock` beside
  it), so two pulls at once keep both of the signers they remember. When
  two first pulls of one repository are signed by different workflows, the
  first to finish is remembered and the other pull fails, pointing at
  `jerboa registry signers forget`. Entries
  written with another spelling of a registry are read under the canonical
  one.
- **A VM run from an image path checks that file again on every start.**
  When another local user runs a VM from a disk image path, the daemon
  records that user and, on each start, opens the path without following a
  final symlink, checks that it is still a regular file the user owns, and
  copies the boot disk from that open file. A start whose file no longer
  qualifies fails with `image path ... is no longer owned by the user who
  ran the VM` (or the open error). VMs run by root or the daemon's own user,
  and VMs created before this version, are unchanged.
- **Fairer upstream DNS forwarding.** When guests together have all 64
  upstream questions outstanding, a guest holding fewer of them now takes the
  slot of the oldest question of the guest holding the most, whose question
  is given up, instead of having its own question dropped.
- **VM recovery checks the user of a process too.** When the daemon looks
  for the Spark supervisor of a VM after a restart, it now takes only a
  process running as its own user, not any process started with the VM's
  socket on its command line.
- **The default outbound policy keeps guests off the host's own public
  addresses.** This covers VMs on a named network, where the daemon
  enforces the policy; a VM on no named network follows Spark's policy,
  which this release does not change. On such a network, guests could reach a
  public IPv4 address assigned to the host as if it were the Internet. Every
  address of the host's interfaces, with its subnet's broadcast address, is
  now refused, and so are the remaining IANA special-purpose ranges
  (`192.0.0.0/24`, `192.0.2.0/24`, `192.88.99.0/24`, `198.18.0.0/15`,
  `198.51.100.0/24`, `203.0.113.0/24`). An explicit `--spark-security`
  egress rule still opens any of them.
- **`jerboad --spark-security` is checked when the daemon starts.** The
  policy must hold only the documented fields (`version`, `mode`,
  `egress`, `dns`, `public_egress`), with `version` 1, `mode` `hardened`
  or left out, at most 64 well-formed `egress` rules and a well-formed
  `dns`; the daemon refuses to start otherwise and says what is wrong.
  These are the rules a VM on a named network already applied; a VM on no
  network used to pass other fields to Spark unchecked, and a misspelled
  field was dropped without a word. **A policy with other fields, such as
  `listeners`, now stops the daemon:** remove them (published ports
  declare a VM's listeners).

- **`jerboa run` says when the image ignores a variable.** A variable given
  with `-e` or `--env-file` that the image does not declare (as a template
  variable, a secret or one its `[init]` reads) still reaches the program's
  environment, as with Docker, and `run` and `compose up` now print a notice
  naming it; an image with no `[templates]` and no `[init]` says so. It is
  also in the `notices` of the API's run response. `jerboa inspect` hides the
  value of a variable whose name says it is a credential (`PASSWORD`,
  `SECRET`, `TOKEN`, `KEY`...), declared or not.
- **Environment values may hold spaces.** `-e 'MOTD=hello world'` and a
  non-secret template variable with spaces (`NGINX_SERVER_NAME="a.test
  b.test"`) are accepted: the environment reaches the guest one variable per
  line, not as kernel boot arguments. A value with a line break is still
  refused for the environment, with an error naming the variable; a
  `multiline` template variable now takes one, and its value reaches only
  the rendered files.
- **`--env-file` follows Docker's format, documented.** A line with only
  `KEY` takes this shell's value (as `-e KEY` now does), quotes are kept
  literally, and `export KEY=...` is refused with the line number and a hint.
- **`jerboa stop` and `jerboa rm` take several VMs**, as Docker's do.
- **`jerboa pull` labels its digests** (`Resolved to recipe ...`, `Disk
  digest: ...`), and `ps`, `status`, `inspect` and the dashboard show the
  name an image was run by instead of its digest or its disk path.

### Added

- **Host folders, copied: `jerboa run -v ./dir:/path:copy`.** The folder is
  copied into a volume of the VM's own when the VM is created, and the
  volume is removed with the VM. It is a copy, not a live folder: changes on
  either side are not seen by the other.
- **Host folders, live: `jerboa run -v ./dir:/path[:ro]`, and in compose.**
  The folder is shared with the VM as a bind mount (virtio-9p): a change on
  either side is seen by the other at once. The guest writes as the user the
  daemon runs as, cannot leave the folder, and cannot change anything with
  `:ro`. The daemon takes folders only from local clients, and only ones the
  client's user owns. It needs a Spark that announces `shared_folders`, as
  Spark 0.3.0 does; with an older one the run is refused and points at
  `:copy`. A VM with
  shared folders cannot be snapshotted.
- **Configuration templates.** An image names configuration files as
  templates in `unikernel.toml` (`[templates] files`) and declares the
  variables they take (`[templates.vars.NAME]`: a default, required or
  not, secret or not). `jerboa run -e` and `--env-file` render them before
  the VM starts, so nginx, haproxy, redis or prometheus are configured from
  the environment although they never read it. The rendered files are on a
  small read-only volume of the VM's own; the image and its digest do not
  change, and an image with templates still pulls and runs, with its
  defaults, on Jerboa 0.1.1. A secret variable is kept out of the VM's
  environment, `jerboa inspect`, the daemon's state and its logs. Building
  such an image needs this release of the daemon. A variable's `pattern`
  (a regular expression the whole value must match) refuses a value its
  place in the file cannot take, a quote in a quoted password say, before
  the VM starts and without showing the value.
- **Database initialization from the environment.** An image with `[init]`
  (`engine = "postgres"` or `"mysql"`) takes `POSTGRES_PASSWORD`,
  `POSTGRES_USER` and `POSTGRES_DB`, or `MYSQL_ROOT_PASSWORD`,
  `MYSQL_DATABASE`, `MYSQL_USER` and `MYSQL_PASSWORD`, like the official
  container images: the first run on a data volume boots the image once,
  reachable only from the host, creates the user, password and database,
  and records it beside the volume, so later runs leave the data alone. The
  passwords are not in the VM's environment, `jerboa inspect`, the daemon's
  logs or any command line; PostgreSQL gets only a SCRAM-SHA-256 verifier.

### Security

- **Build steps cannot read the account's credential stores under another
  `HOME`.** The build sandbox hides `~/.jerboa`, `~/.aws`, `~/.docker`,
  `~/.gnupg` and the other credential stores of the home directory the user
  database gives the account, as well as those of `$HOME` when it differs.
- **`jerboa inspect` hides credentials by the words of a name, not by what
  it contains.** A name is split at `_`, `-`, `.` and camelCase and its
  words are compared whole: `stripeApiKey`, `NGROK_AUTHTOKEN` and
  `HTTP_AUTHORIZATION` are hidden, while `PUBLIC_KEY`, `AUTH_URL`,
  `PRIVATE_NETWORK`, `TOKENIZER`, `SECRETARY`, `PASSWORDLESS` and names
  ending in `_FILE`, `_PATH` or `_DIR` are shown. A doubtful name such as
  `AWS_ACCESS_KEY_ID` or `MYSECRETVALUE` is still hidden (see build
  concepts).
- **A `copy_from` artifact of a multi-stage build is the file its stage
  produced.** When a compiled stage that a later stage copies from ends, the
  build checks that its output is a regular file and copies it to a private
  temporary file outside the project, which `copy_from` then packages. A
  later stage that writes the same path (every Go stage writes
  `.jerboa-build-binary`) or replaces it no longer changes what is copied:
  before, `copy_from` of an earlier Go stage got the last Go stage's
  binary.
- **Build steps keep to the directories they were given.** On macOS a
  confined step can no longer remove, move or replace the project
  directory, its caches or its `TMPDIR` themselves, and every step checks
  that the project is still the directory the build started with and that
  each cache is a directory of its own; a link in a cache's place fails
  the build. Confined steps cannot write the
  project's `.git`, and on macOS they no longer write to the per-user
  `DARWIN_USER_CACHE_DIR`: Clang's and Swift's module cache is the
  project's own (`CLANG_MODULE_CACHE_PATH`). The cargo registry
  credentials copied into a project's cache are removed when each step
  ends, and the copy replaces a link at its name instead of writing
  through it.
- **Ops packages name their program inside the package.** A
  `package.manifest` whose `Program` has a `..` element or a Windows drive
  or UNC path is refused when the package is loaded, and `jerboa pkg load`
  takes the program only from a regular file inside the package directory.

- **`jerboa daemon start` on macOS keeps to the HOME it runs with.** The
  launchd job now sets `HOME`, so the daemon keeps its store, signing
  policy and socket under that home's `.jerboa`. A daemon started with a
  HOME other than the account's own gets a launchd label of its own
  (`dev.jerboa.daemon.home-<hash>`), so `start`, `restart` and `stop` from
  a sandbox, CI or a test never replace or stop the user's daemon or the
  one Jerboa Desktop manages.

### Fixed

- **`--cpu-shares` works across 1-10000 on macOS.** A weight is mapped to a
  nice value between the daemon's own and 19, so no weight asks for more
  priority than an unprivileged process may take: weights of 2048 and above
  failed with `native CPU priority: permission denied` when the daemon ran
  niced. The mapping is documented in the CLI reference and the macOS guide.
- **`-e` and `--env-file` refuse a value that is not valid UTF-8** instead of
  sending it with the bytes replaced by U+FFFD. The error names the variable,
  not its value.
- **A published port that is taken says so on macOS and Windows.** The
  error is `host port 127.0.0.1:8080/tcp is already in use by another VM or
  program`, not Spark's raw JSON, and other boot and exit errors show Spark's
  message without the JSON around it.
- **The system-call hint is shown only for a program that failed.** A
  program that probed for a missing call and later exited with status 0 no
  longer gets it; `run --attach` now prints hints for a program that failed,
  before the error, where it printed them only after a clean exit.
- **`rmi` refuses the tag a VM was run by** while another tag keeps the
  disk, and `rmi registry:port/name` without a tag removes its `:latest`
  instead of reading the port as a tag.
- **`snapshot create` checks the name and the VM before it says it is
  capturing:** a snapshot of that name, a VM with no Jerboa network or one
  sharing host folders live are refused first. `inspect` shows the VM's
  network (`network` in its JSON).
- **`volume migrate` names the directory it looked in** when it holds no
  volume of that name.
- **`registry verify --output json` and `config list --output json` print
  JSON.**
- **Docs:** `exec` no longer suggests `SIGHUP` reloads any server (a server
  that reloads by restarting workers cannot in a unikernel) and names
  `jerboa stop --force` for `SIGKILL`; `compose.md` limits the subnet overlap
  check to Linux; `completion --no-descriptions` is documented.
- **Arguments that were accepted and ignored are refused.** `--output`
  other than `table` or `json`, `version --channel` other than `stable` or
  `beta`, `--cpu-shares 0` (and over 10000, with the value in the error), VM
  names with spaces or symbols (`--name`), image names and tags with spaces
  (`build --name`, `--tag`, `jerboa tag`), and a live folder at `/.jerboa`
  or under it.
- **`network create --subnet` refuses the host's networks on Linux again.**
  A subnet that overlaps an address or route of the host (its LAN,
  `docker0`, a VPN), the default route aside, is refused, as documented.
- **Errors speak of the user's terms.** Daemon errors lose the `client run:`
  and `spark start <id>:` prefixes, a configuration Spark refuses no longer
  says `HVF` on KVM, a missing network or volume is named instead of the
  path of its `meta.json`, a bad memory size says so instead of
  `parseMiB: strconv.Atoi`, an image that was never pulled says to pull it
  (with `--pull never`) instead of asking for an absolute path, a port
  published twice names the port, a refused request no longer ends in
  `(rpc -32602)`, and `POSTGRES_PASSWORD initializes` agrees with its verb.
- **No system-call hint for a program that is still running.** Programs
  that probe for an optional system call and fall back (MySQL 8.4 does at
  startup) make the kernel log `unimplemented system call`. `jerboa logs`
  and the `build --smoke` test no longer present that line as the cause of a
  failure while the VM is running; it is explained once the program stops.

- **Names in `jerboa dns`, `doctor`, `system df`, `system prune` and
  `pkg from-docker` print clean.** VM names, image references, daemon
  messages and a Docker image's Entrypoint and Cmd lose terminal control
  sequences and line breaks before they are printed, as in `jerboa ps`.
- **Fairer connection limits per client.** A published port's TCP
  connections count against the remote client address as well (an IPv6
  client by its /64): one address holds at most 128 across the network's
  published ports, so it cannot use up the per-network budget of 1024. UDP
  flows and loopback clients keep only the per-VM and per-network limits.
  When the daemon's 64 handshake slots are all taken, a new peer now takes
  the oldest slot of the peer holding the most (when it holds at least two
  more) instead of being answered
  `daemon busy`, and IPv6 peers count by their /64.
- **Dashboard and metrics failure budgets per local user (Linux).** Wrong
  tokens sent from loopback to the dashboard or `/metrics` count against the
  local user that owns the client socket rather than against every loopback
  client, and a dashboard sign-in from loopback is bound to that user. When
  the owner of a loopback socket cannot be found, the client counts as the
  shared loopback client, as before.
- **`--identity` adds to the signing rules instead of replacing them.**
  `jerboa pull --identity` and `jerboa registry verify --identity` now
  require the image to be signed by that identity *and* by the rule of
  `policy.json` (always one for `jerboa/`) or the remembered signer of the
  repository, where one applies. A different signer than the rule's is
  refused; a narrower one (a workflow or ref of the same repository) works
  as before. Without a rule, `--identity` is the requirement, as before.
- **The daemon checks signatures on every pull.** `Image.Pull` of the
  daemon's API runs the same Sigstore check as `jerboa pull` (the policy, the
  official images' rule, the remembered signers, and `--identity` and
  `--verify`, now sent with the request) before it fetches anything, so a
  client other than the CLI cannot store an image the check refuses. The
  daemon reads `policy.json` and `signers.json` from `~/.jerboa` of the user
  it runs as (the CLI's, when both run as the same user) and logs the
  directory at start; `jerboad --signing-dir` or `JERBOA_SIGNING_DIR` names
  another one, for a daemon that runs as a different user. Without a home
  directory or with a relative signing directory, push and pull are
  disabled.
- **`run --verify` checks the Sigstore signatures of pulled images.**
  `jerboa run --verify enforce` (and `warn`) accepted only a signature made
  with `jerboa sign`, so official images signed in CI failed with `no
  signature found`. Without such a signature it now checks the Sigstore
  signatures of the recipe the image was pulled from, as `jerboa pull
  --verify` does (the policy's rule, the remembered signer, else the
  registry's record of the publisher), and runs the VM only on the disk that
  recipe names. Under `enforce`, a missing image is pulled only if it is
  signed.
- **Pull and registry messages.** A pull the daemon's own signature check
  refuses fails at `Checking signatures in the daemon`, not at the download;
  a signature failure states each cause once, on one line; `jerboa registry
  signers --output json` prints JSON.
- **Flags checked before the work.** `jerboa build` refuses a bad
  `--size-report` or `--lang` before building; `snapshot create` checks the
  name and that the VM is running before it says it is capturing; `registry
  repo rm` checks the login before asking to confirm, and an answer of no
  exits with an error; `registry repo edit` refuses more than three
  categories before asking for a login; `pkg` commands refuse a `--source`
  other than `ops` or `jerboa`.
- **`volume create --size 0` is refused** instead of creating a 1 GiB
  volume, and new volume disks are created with mode `0600`.
- **Readable listings.** `snapshot ls` shows sizes like other listings and
  the VM by its name; `volume ls` and `volume inspect` print indented JSON;
  `compose ls --output json` shows the
  compose file, its directory and the `compose-<hash>` id instead of a state
  file that no longer exists; `dns list` shows the aliases a VM answers to,
  such as compose service names.
- **`rmi` of a tag another tag keeps** is allowed while a VM runs the other
  tag, and a digest prefix that names several images is reported as
  ambiguous instead of not found.
- **`pkg remove` and `pkg load`.** `pkg remove` without `--platform` no
  longer removes every platform of a package downloaded for several (it asks
  which); `pkg load` stores its image as the package's `name:version`
  instead of always `pkg-load:latest`.
- **`logout` without a session** writes no credentials file.
- **`pkg from-docker` explains a docker CLI that cannot reach its daemon**
  (its context is read from `$HOME/.docker`: set `DOCKER_CONFIG` or
  `DOCKER_HOST` when `HOME` points elsewhere).
- **`system df`** says which prune flags free its RECLAIMABLE column.
- **Docs.** The nginx host-folder example serves `/etc/nginx/html`;
  `compose.md` no longer mentions a `jerboa start` command; host folders
  document the links a VM can create in a shared folder; `images recipe`
  explains the empty-digest `boot` and `kernel`.
- **`--memory-max` stops VMs on macOS.** The watchdog measured only Spark's
  supervisor process, a few MiB; it now counts the VMM process that holds
  the guest's memory, as `jerboa stats` does.
- **`jerboa stats` and the dashboard measure the VM on Linux.** They read the
  whole Spark process tree, VMM included, instead of the supervisor alone,
  and CPU is measured in the right unit: an idle VM no longer reads 200%.
- **A VM whose VMM dies is noticed.** When Spark's VMM process, or the
  helper its network runs in, ends while the supervisor goes on reporting
  the guest running (Linux, Spark 0.3.0), the daemon now marks the VM
  stopped as a failure within a few seconds, ends the supervisor, applies
  `--restart`, and `jerboa run --attach` exits with an error instead of
  waiting for ever. The failure no longer reads `HVF guest exit` on Linux
  and Windows.
- **A stopped VM shows no health.** `jerboa ps` and the dashboard no longer
  keep showing the last `healthy` of a VM's health check after it stops.
- **Health checks report the guest.** A `tcp:` check of a VM on the
  user-mode network (no `--network`) no longer reports a closed guest port
  as healthy because the host side of the published port accepts: a
  connection that is closed or reset at once counts as closed. An `http:`
  check never follows a redirect, also through a VM's own network, so a 3xx
  is healthy as documented.
- **`jerboa logs` of a VM taken over after a daemon restart says why it is
  empty.** Its console went to the previous daemon; the log now says so.

- **`jerboad --trace-addr` starts.** The daemon's tracing resource no
  longer conflicts with the OpenTelemetry SDK's default one (`conflicting
  Schema URL`), which kept the daemon from starting, with or without a
  collector.
- **`jerboad` checks its flags at startup.** A `--jerboa-kernel` that is
  missing, unreadable, empty or not a regular file stops startup with the
  path, as the docs say, instead of failing the first `run`. A
  `--log-format` other than `text` or `json` is refused. A flag error is
  one line that points to `jerboad --help`, without the whole usage, and
  the error for a TCP endpoint without a token names `--auth-token-file`
  or `JERBOA_AUTH_TOKEN` instead of the deprecated `--auth-token`.
- **Disabled pulls say why.** When the daemon's signing directory cannot be
  used (no home directory, or a relative `--signing-dir` or
  `JERBOA_SIGNING_DIR`), `jerboa pull` and `push` now get the reason, not
  only `registry push and pull are disabled`.
- **`jerboa daemon status` on Linux.** The `daemon` group now exists on
  Linux as documented: `status` reports whether the jerboad service answers
  (and honours `--host`), and `start`, `stop`, `restart` and `logs` name the
  `systemctl` or `journalctl` command to use. `jerboa config set` on Linux
  no longer suggests `jerboa daemon restart`: for `daemon.token` it says the
  service keeps its own token, and for the other daemon settings how to
  give the service the flag.
- **`--store` is documented as what it is.** The CLI's global `--store`
  only tells `jerboa volume migrate` where an older CLI kept its volumes;
  a store with no volumes beside it now fails the migration with that path
  instead of creating an empty directory.

- **`--cpu-shares` and `--memory-max` work after a VM with published ports
  (Linux).** The daemon enters its `daemon` cgroup as it starts, before it
  launches any VM, instead of when the first VM asks for a limit: a VM
  started before that left the service's cgroup unable to hold per-VM
  cgroups, and every limit failed with `operation not supported` until the
  daemon restarted. A daemon without a delegated cgroup starts as before.
- **A token in the environment no longer locks the CLI out of a daemon on a
  Unix socket.** With `JERBOA_AUTH_TOKEN` (or `daemon.token`) set, a daemon
  serving a Unix socket without a token failed every command with
  `method not found: Auth.Challenge`; the CLI now uses it, since the socket's
  permissions decide who may, when the socket's directory is the user's (or
  root's) and closed to others. A tokenless daemon on TCP, or on a socket in
  a shared directory such as `/tmp`, is refused with a message that says what
  to do.
- **`jerboa daemon start` and `restart` check their flags as `config set`
  does.** `--log-format yaml` (or a malformed `--metrics-addr`, `--ui-addr`,
  `--trace-addr`) is refused before the daemon is stopped or `config.toml`
  is written, and a value already in `config.toml` that the daemon would
  refuse is named, with how to fix it, instead of a daemon that never starts.
- **`jerboa config set` refuses a relative `daemon.endpoint`** (`bogus`) and a
  `daemon.jerboad_path` that does not exist.
- **`jerboa daemon status` exits with status 1 when the daemon does not
  answer**, on every platform.
- **macOS: a daemon started with another `HOME` is found under either
  spelling of it** (`/tmp/x` and `/private/tmp/x`), and gets a private
  `TMPDIR` of its own instead of the user's.
- **`jerboad --spark-security` errors speak of the policy file.** A field of
  the wrong type is named as the file spells it (`egress[0].port must be a
  whole number from 0 to 65535`), a file that is not JSON gets the same
  `jerboad: --spark-security <path>:` prefix as every other error, an inline
  JSON value is pointed at the file it should be, and `"listeners": []` is
  refused like any other `listeners`. The help says the flag takes a path.

## [0.1.1] - 2026-12-13

### Added

- **`[program] fork`, `user` and `cwd` in `unikernel.toml`.** `fork = N` asks
  for the kernel's fork capability (fork without exec, up to N processes),
  which servers that fork copies of themselves need, PostgreSQL first among
  them; `user = "UID:GID"` and `cwd` say who the program runs as and where it
  starts. They apply to every build, not only raw ones. A daemon from before
  this release would ignore them, so `jerboa build` refuses to send them to
  one and says to restart the daemon.
- **PostgreSQL and MySQL as first-party packages.** `postgresql`
  (19.0, 18.7 and 17.12, built from the upstream source) and `mysql` (8.4.11
  LTS, Oracle's generic Linux build), for linux/amd64 and linux/arm64, with
  the defaults of the official Docker images: superuser `postgres` with
  password `postgres`, and `root@'%'` with password `root`: change them
  before publishing the port beyond `127.0.0.1` (the examples publish on
  localhost only). initdb and `mysqld --initialize` run when the package is
  built; seed a volume from the package to keep the data. Every installation
  of one PostgreSQL version shares the cluster's system identifier that
  initdb chose (see `examples/postgresql`). Their linux/amd64 builds are
  booted under KVM and logged into before the index can list them; the
  linux/arm64 builds are published built but not booted. A data directory
  initialized at build time never rebuilds to the same bytes, so a rebuild
  of a published version keeps the published archive instead of stopping
  the whole publication as a conflict (`"reproducible": false` in the
  recipe).
- **`jerboa volume create --from-dir` and `jerboa volume seed --from-dir`**
  seed a volume from a directory of this machine, its contents at the
  volume root: configuration, routes or a site that an image reads where
  the volume is mounted change without building the image again. Links
  inside it are refused rather than followed; the directory itself may be
  named through one (`/tmp` on macOS).
- `jerboa pkg create --map DIR=/guest/path` records an empty directory
  (resolved in `--sysroot` like any mapped file); a directory with
  contents is refused, since its files would be left out.
  A package's empty directories now reach the image: the package store
  used to list only its regular files.

### Changed

- **The database examples use the first-party packages.**
  `examples/postgresql`, `mysql`, `flask-postgres` and `flask-mysql` build
  from `postgresql:18.7` and `mysql:8.4.11` instead of
  `eyberg/postgresql:11.3.0` (an unmaintained threaded fork of PostgreSQL 11
  whose superuser is `eyberg`) and `eyberg/mysql:5.7.29` (out of support).
  The docs, `jerboa init --lang raw` and the help of
  `jerboa volume` recommend `pkg_source = "jerboa"`; `ops` stays available
  and is still the default source.

### Fixed

- **`eyberg/opencloud` and other packages that keep their state in `/home`
  start again.** Since the ops packages got an `/etc/passwd`, a program run
  as root got `HOME=/root` whatever the package shipped, and
  `eyberg/opencloud`, whose configuration is in `/home/eyberg`, no longer
  started unless run with `-e HOME=/home/eyberg`. When nothing sets `HOME`,
  the build now takes it from the `/etc/passwd` a package ships (the entry of
  the user the program runs as), or else from the one directory the packages
  put under `/home`, and only then uses `/root`; root's entry in the
  generated `/etc/passwd` names the same directory. A `HOME` in the
  package's manifest, `[env]` or `jerboa run -e` still wins. Images of such
  packages have a new digest.

- **A build or a volume seed stops when its client goes away.** After a
  `jerboa build` or `jerboa volume create --seed-pkg` was interrupted
  (Ctrl-C, a CLI killed by a timeout, a lost connection), the daemon kept
  running burrow to the end, with the staged tree and the image or volume on
  disk, for a reply nobody would read; a seed also kept the daemon's resource
  lock until then. Found when a 900 s build timeout left burrow assembling a
  2.4 GB image, beside a 2 GB staged tree, for minutes. The daemon now ends
  burrow and removes its temporary files as soon as the client hangs up.

- **A library that a program loads by path also answers its siblings that ask
  for it by name.** When a program names a library by path (`DT_NEEDED
  ./libdnssec.so.9`) and another of its libraries asks for `libdnssec.so.9`,
  glibc uses the copy already loaded, whose `DT_SONAME` matches. Jerboa's
  build looked only in the library directories and failed with `missing
  dependency libdnssec.so.9`; eyberg/knotd now builds and starts.

- **`jerboa pkg search --source jerboa` lists every version.** It showed
  one version per package, the first the index lists, which is the oldest
  published: `caddy 2.7.6` while `2.11.7` exists, `traefik 2.11.60` beside
  `3.7.16`, `redis 7.2.4`, `nginx 1.24.0`, and only one of `postgresql`
  `19.0`, `18.7` and `17.12`. It now lists each matching package's versions
  newest first, packages in name order (the order was random before), like
  `--source ops` does.
- **Packages from the ops ecosystem build and start as they do under ops.**
  A test of the 421 `eyberg` packages on x86_64 found jerboa refusing or
  breaking packages that ops runs:
  - The program of a package with no `[program]` is the `Program` of its
    `package.manifest`, and `Args` is the whole argv, so the program gets
    `Args[1:]`. Jerboa took `Args[0]` as the program, which failed builds
    whose argv[0] is a word such as `start` or `-b` (filed, surreal,
    opensearch, centrifugo and 7 more) and ran the JVM packages from a stray
    copy of `java` at the image root, which loaded the wrong `libjli.so`
    (`undefined symbol: JLI_InitArgProcessing`). When `Args[0]` is an
    absolute path to a copy of the program, as in `eyberg/postgresql`, it
    still runs from there.
  - ELF files the program does not load (object files, the native libraries
    of other platforms in JVM and Node applications) no longer stop the
    build; a package whose ELF files are all for another platform still does.
  - Only the program's own `PT_INTERP` names the dynamic linker. The
    interpreter glibc's `libc.so.6` records was required too, and failed
    packages built on Arch (envoy, python, bun, fdb and 5 more) with
    `"/usr/lib/ld-linux-x86-64.so.2" not found in image`, though they ship
    the linker at `/lib64`.
  - A library glibc loads by itself (`libnss_dns.so.2` and the like) whose
    dependencies a package does not ship is left out with a warning instead
    of failing the build (`libnss_dns.so.2: missing dependency
    libresolv.so.2`: haproxy, perl, the JVM packages on Java 8).
  - Images have an `/etc/passwd` and `/etc/group` naming root, as ops images
    do, and a program run as root gets `HOME=/root` unless something sets
    `HOME`. Programs that look their user up (influxdb, dolt, thttpd `-u
    root`, wasmer) stopped at start without them.
  - An image holds the package's `sysroot/` and the program its
    `package.manifest` names, and nothing else from the package, as ops builds
    it. Jerboa also put every other file of the package at `/<file name>`,
    where it collided with a `sysroot/` file of the same name, and the build
    failed with `different content collides at /README.md` (tomcat, drupal,
    gatsby, roundcube, vtiger), `/db.sqlite` (coroot) or `/HEAD` (coldframe).
    A `README.md`, `config.json`, `.git` or `data/` beside `sysroot/` no
    longer reaches the image, so an image built from such a package gets a
    new digest, and a `[program] path` naming one of those files must name
    a file in `sysroot/` instead.
  An image built from the same input therefore gets a new digest.
- **`jerboa system df` counts as reclaimable only what `jerboa system
  prune` removes now.** Build cache written or reused in the last hour, which
  prune keeps for a build that may still be running, and volume leftovers of
  the last hour no longer count; df could report gigabytes that prune then
  left in place.
- On Windows, stopping or removing a VM whose guest had already exited after
  the daemon restarted no longer fails with "TerminateProcess: Access is
  denied"; the VM is stopped as on Linux and macOS.
- **`jerboa logs` explains a system call the kernel does not have again.** It
  looked for the old kernel's `unimplemented syscall` and missed the Rust
  kernel's `unimplemented system call N`. The help of `jerboa snapshot` and of
  `jerboa run --emulate-x86`, `--disk-io-engine` and `--volume-cache` now says
  what Spark does: snapshots work on every platform, with volumes, and Spark
  refuses x86 emulation, `async` disk I/O and the `unsafe` volume cache.
- **A volume that does not mount is warned about again.** `jerboa inspect`
  looked for the old kernel's `storage: mount point` lines, which the Rust
  kernel never prints, so a volume that failed to mount went unnoticed and its
  writes were lost on stop. It now reads the Rust kernel's
  `mount <path>: <reason>` line and shows the reason in the warning. A mount
  point missing from the image is no longer a failure: the kernel makes it, so
  it need not be listed in `[build] dirs`.
- **The registry and port-forward metrics count.** `jerboa_push_total`,
  `jerboa_pull_total`, `jerboa_push_errors_total` and
  `jerboa_pull_errors_total` follow the daemon's pushes and pulls, and
  `jerboa_port_forwards_active` the published ports of running VMs; they
  stayed at 0. `jerboa_vm_restarts_total` already counted restarts by the
  restart policy, which the docs now say.
- **Ops packages whose archive lists its top directory without a trailing
  `/` work.** The directory was not stripped, so the build saw neither the
  package's `package.manifest` nor its `sysroot/`: radiosilence/nano-web
  0.1.7 and 0.1.8 and eyberg/bob 0.0.2 needed an explicit `[program]`, and
  magnan/axonet-router v0.1 and BleedingDev/bun 1.3.5 missed their shared
  libraries. A package already extracted that way is extracted again on the
  next build.
- **`jerboa pkg search --platform` filters by architecture** for ops
  packages, the default source; it listed both.
- **Rebuilding unchanged code gives the same image digest.** The disk was
  stamped with the time of the build, so every build was a new image. Its
  files are now stamped `SOURCE_DATE_EPOCH`, or 1980-01-01 when it is unset.
- **`jerboa build` and `jerboa images` show what an image occupies** (6.4MB
  for a small Go server), not the length of its sparse disk (71.0MB), which
  counts the free room the program may write into. `--output json` gives both
  as `stored_size` and `disk_size`.
- The docs say that `jerboa stats` network counters are sampled every
  100 ms, so a reading right after a request may not count it yet.
- **A volume whose name has a dot can be mounted.** `jerboa volume create
  pg-17.12` worked, but `jerboa run -v pg-17.12:/data` failed with `Label
  "pg-17.12" must not contain ... '.'`. The dot was refused for the C
  kernel's boot arguments; the label now reaches the Rust kernel through
  Spark's mounts file, where a dot is harmless.

## [0.1.0] - 2026-12-11

### Changed

- **Jerboa starts again at 0.1.0, on Spark and the Rust kernel only.** Every
  VM, on Linux, macOS and Windows, runs Jerboa's Rust kernel on the Spark
  hypervisor: KVM on Linux, Hypervisor.framework on Apple Silicon and the
  Windows Hypervisor Platform on Windows. There is no upgrade from 0.64.0 or
  earlier: install 0.1.0 afresh and rebuild your images (#392, #393, #394,
  #395, #396).
- **A release pins the runtime it was tested with.** Each release ships the
  Spark that `spark.lock` pins (0.2.1) and the Rust kernel and `burrow` that
  `rust-kernel.lock` pins (0.2.0), and names them in its signed manifest as
  the `spark`, `kernel` and `burrow` components. Every file is checked
  against the SHA-256 its lock records and against the build provenance of
  the release workflow that produced it at the pinned tag. `jerboa version`
  lists them. The manifest also names a `jerboad` for Windows.
- **`jerboad` runs as an ordinary user on Linux.** It needs `/dev/kvm` (the
  `kvm` group), not root or `CAP_NET_ADMIN`. Guest networks are the daemon's
  own switch, as on macOS: no bridges, tap devices or nftables tables, and
  published ports are served by the daemon. `jerboad` finds Spark with
  `--spark-bin` (default: `spark` on the PATH, else beside `jerboad`), the
  kernel with `--jerboa-kernel` and `burrow` with `--burrow` (default: beside
  `jerboad`, else on the PATH).
- **The Linux installer sets up Spark.** `install.sh` needs `/dev/kvm` and
  installs Spark, the Rust kernel and `burrow` in
  `/usr/local/libexec/jerboa`, beside `jerboa` and `jerboad`, each checked
  against the SHA-256 the installer pins. The `jerboad` service runs as the
  `jerboa` user in the `kvm` group with `CAP_NET_BIND_SERVICE` only.
- **`--cpu-shares` and `--memory-max` work without root on Linux.** Each
  VM's Spark starts in a cgroup below the daemon's own, which the
  `jerboad` service now delegates (`Delegate=cpu memory`), instead of in
  `/sys/fs/cgroup/jerboa`, which only root could create. Spark's VMM and
  network processes are in it from the start, and it is removed when the VM
  stops or, after a crash, when the daemon starts again. A daemon whose
  cgroup is not delegated refuses the run and says how to delegate it.
- **The macOS app carries the kernel and `burrow`** beside `jerboad`, so the
  daemon finds them without flags.

### Added

- **Snapshots of VMs of the Rust kernel on macOS, Linux and Windows.**
  `jerboa snapshot create` and `restore` now work for a VM of the Rust kernel
  on a named network, on Apple Silicon, on Linux with KVM and on Windows with
  the Windows Hypervisor Platform. They are still refused on an ARM64 host
  whose VMs get a GICv2 (a Raspberry Pi 4 or 5), with the reason. See
  [docs/snapshots.md](docs/snapshots.md).
- **Snapshots of VMs with volumes.** A snapshot holds a copy of each volume,
  and a restore opens the volumes in place, so what the restored guest writes
  reaches them. A restore is refused, and the VM stays stopped with its
  volumes untouched, when a volume changed since the snapshot (`a volume
  changed since the snapshot`, naming it) or another running VM has it. A
  graceful `jerboa stop` writes to the volumes as the guest unmounts them:
  stop a VM you mean to restore with `jerboa stop --force`, or restore with
  `jerboa snapshot restore --discard-volume-changes`, which puts the
  snapshot's copy back in each writable volume first and so discards
  everything written to it since the snapshot (`discard_volume_changes` in
  `VM.SnapshotRestore`; read-only volumes are never overwritten). Restoring a VM
  with volumes needs Spark 0.2.0 or later, which this release ships; creating and
  restoring take longer, and snapshots take more space, with large volumes.
- **Jerboa Desktop on Windows runs the engine natively.** The installer
  carries `jerboad.exe`, Spark, `burrow.exe` and the x86_64 Rust kernel
  beside `jerboa.exe`, turns on the Windows Hypervisor Platform, and the app
  starts and stops the daemon with `jerboa daemon start|stop|restart`, as the
  CLI does. No WSL is involved.
- `jerboa daemon dial-stdio` (hidden) relays its standard input and output to
  the daemon's socket, for clients that cannot open a Unix socket on Windows,
  such as Jerboa Desktop. It never starts the daemon.
- On Windows each VM boots a copy of the kernel in its own temporary
  directory, not the installed file. Spark gives a VM access to the kernel
  by changing the file's access list, which a standard user cannot do to a
  kernel installed under Program Files, so the VMs of a standard user failed
  to boot with `jkernel: access list: Access is denied`. The installed
  kernel is no longer changed.
- **Images of the Rust kernel.** `jerboa build` makes them with `burrow
  mkfs` (manifest `schemaVersion` 2, `"kernel": "jerboa"`) and warns of the
  system calls the program makes that the kernel does not have. `jerboa run`
  boots them with environment, published ports, volumes, logs and a clean
  `stop`.
- **Push and pull.** An image records a recipe that carries its disk in
  chunks of 1 MiB (toolset `jerboa-disk/1`): `jerboa push` uploads only the
  chunks with data, each once, and `jerboa pull` writes them in place and
  checks the disk against its digest without running any tool. See
  `docs/registry.md`.
- **Volumes on Burrow,** the Rust kernel's file system: `jerboa run -v`
  formats a new volume the first time an image mounts it.
- **Jerboa on Windows without WSL2 (preview).** `jerboad.exe` runs as a
  process of the user; no administrator is needed once the Windows
  Hypervisor Platform is on. `jerboa daemon start|stop|restart|status|logs`
  manage it, the first command that needs it starts it, and `jerboa doctor`
  says when the Windows feature is missing and how to turn it on. See
  `docs/windows.md`.
- **VMs give back the memory they free.** The kernel reports free blocks of
  2 MiB and more to Spark through a virtio-balloon about two seconds after
  they are freed, and Spark returns them to the host; `jerboad
  --memory-reclaim=false` turns it off.

### Removed

- **QEMU and Firecracker.** `jerboad --hypervisor`, `--qemu`, `--fc-bin`,
  `--fc-kernel`, `--fc-metrics-dir` and `--port-publish`, `jerboa daemon
  --hypervisor` and the `hypervisor` key of `jerboa config` are gone, with
  the nftables guard and kernel NAT they needed on Linux, and so are the
  installer's `HYPERVISOR`, `FIRECRACKER_VERSION`, `FIRECRACKER_SHA256` and
  `FC_ARCH` variables and the `hypervisor` input of the `setup-jerboa`
  action. Spark runs on Apple Silicon only, so macOS on Intel and x86
  emulation on Apple Silicon are not supported.
- **WSL2.** Windows runs `jerboad` natively only: the WSL2 distro (and the
  `distro` component of the release manifest), `jerboa daemon install`,
  `reinstall` and `uninstall`, and the `daemon.backend` key of `jerboa
  config` are gone. A configuration file that still sets `daemon.backend` is
  read without it.
- **The C kernel.** `jerboa build --kernel` and `--layout`, `jerboad
  --tools-dir` and `--spark-kernel`, `jerboa kernel`, TFS volumes and
  `jerboa volume convert` are gone, and `~/.jerboa/tools` is no longer read
  or written. An image of the C kernel (manifest schema 1) is refused with a
  message to rebuild it, and `jerboa pull` refuses a C-kernel recipe. The
  kernel source moved to
  [JerboaVM/jerboa-kernel](https://github.com/JerboaVM/jerboa-kernel).
- **Network bridges and drivers.** Every network is the daemon's own switch,
  so `jerboa network ls` no longer prints the `DRIVER` and `BRIDGE` columns,
  its JSON and that of `network create` and `network inspect` drop the
  `driver` and `bridge` fields, `jerboa network create --driver` is gone,
  and so is the `jerboa_bridge_count` metric. A network created by an
  earlier version is listed and used as before. A compose file's `driver:`
  is still accepted, and ignored.

### Fixed

- **Jerboa 0.1.0 refuses every release manifest signed before the restart.**
  The manifests of 0.64.0 and earlier carry the same signature, and 0.64.0 is
  a higher version than 0.1.0, so a client of the new line with no state of its
  own would have taken a replayed one for an update. The oldest manifest it
  accepts is now later than all of them. The release candidate also builds when
  no release is published yet, using that floor, instead of failing to download
  the stable channel.
- `scripts/rust-kernel.sh` fetches burrow on Windows: the release names it
  `burrow-VERSION-windows-x86_64.exe`, and the script asked for the name
  without `.exe`. On Windows it copies the files to their short names
  (`jkernel-x86_64.boot`, `burrow.exe`) instead of linking them.
  `scripts/spark.sh` takes `spark.exe` from the Windows archive, and Spark's
  `LICENSE` on every host.
- **A VM on a Jerboa network on macOS can resolve names.** Spark tells the
  kernel to ask the network's gateway for names, and the daemon answered
  only at its own resolver address, so lookups of other VMs and of public
  hosts timed out. The daemon now answers at the gateway too.
- **A VM that was booting when the daemon was killed no longer leaves its
  Spark process running.** The daemon recorded the process only once the VM
  was ready, so a daemon killed during the boot came back with no record of
  it, and the process outlived the VM. It is now recorded as soon as it is
  launched, and the restarted daemon adopts it like any other running VM.
- **A daemon killed just as it launched a VM's Spark process no longer leaves
  that process running.** Between the launch and the record of its process
  the VM was still recorded as created (or, for a snapshot restore, the
  restore journal named no process), so the restarted daemon knew of nothing
  to stop. A VM is now recorded as starting before its Spark process is
  launched, and the restarted daemon finds the process of a start or restore
  it did not finish by the VM's API socket, ends it and marks the VM stopped.
- **The daemon recovers when its runtime directory is removed from the temp
  directory.** A temp-dir cleaner (systemd-tmpfiles, macOS's periodic sweep)
  that removed `jerboa-run-<uid>` under a running daemon made every later
  VM start and snapshot restore fail with "bind: no such file or directory"
  until the daemon restarted. The daemon now makes the directory again.
- **`jerboa build`, `jerboa pkg load`, `jerboa volume seed` and
  `jerboa volume migrate` no longer wait forever on a daemon that dies while
  answering.** On Windows the
  daemon's close does not always reach the CLI, which kept waiting for the
  rest of a reply that had already begun. The CLI now gives up when a begun
  reply sends nothing more for 15 seconds; how long the daemon works before
  it answers is still not limited.
- **On macOS and Windows, publishing a port that is already taken fails
  `jerboa run`.** Spark 0.2.0 started the VM anyway, without that port, and
  only its log said why. Spark 0.2.1, which this release ships, does not
  start the guest until its network has opened every published port, and
  the daemon reports `spark boot failed: ... Address already in use`.

### Security

- **Built with Go 1.27.5 and `golang.org/x/net` 0.64.0**, which fix
  GO-2026-7052 (excessive CPU when an HTTP response carries many trailers).

[Unreleased]: https://github.com/JerboaVM/jerboa/commits/main
[0.1.5]: https://github.com/JerboaVM/jerboa/tree/main/docs/releases/v0.1.5
[0.1.4]: https://github.com/JerboaVM/jerboa/tree/main/docs/releases/v0.1.4
[0.1.3]: https://github.com/JerboaVM/jerboa/tree/main/docs/releases/v0.1.3
[0.1.2]: https://github.com/JerboaVM/jerboa/tree/main/docs/releases/v0.1.2
[0.1.1]: https://github.com/JerboaVM/jerboa/tree/main/docs/releases/v0.1.1
[0.1.0]: https://github.com/JerboaVM/jerboa/tree/main/docs/releases/v0.1.0
