# jerboa-bench: Jerboa v0.1.5 against Docker

Raw results of [`jerboa-bench`](../../benchmarks.md) on 2026-12-21. The tool compares start-up, memory and image size for the same test service on Jerboa and on Docker. Each directory holds:
- `bench.json`: metadata, image sizes, summaries and every run;
- `bench.csv`: one row per run;
- `bench.txt`: the printed summary;
- `host.txt`: the host.

Directories:
- `linux/`: the Linux host.
- `mac/`: the Mac, with Docker Desktop on the Apple Virtualization framework. That is the virtual machine manager Docker Desktop 4.95.0 used by default on this Mac; the setting had never been changed.
- `mac-docker-vmm/`: the same Mac run again the same day, with Docker Desktop set to Docker VMM (`libkrun`). The Docker Desktop log showed the `linux/libkrun` engine and its `com.docker.krun` process for the whole run.

Host names and local paths have been replaced.

## Setup

- **Jerboa:** the published v0.1.5 binaries. On Linux these are the `stable.json` artifacts, their SHA-256 checked. On the Mac the CLI and daemon come from the signed `Jerboa Desktop.app`. The stack is Spark 0.3.2, the Rust kernel 0.2.0 and burrow 0.2.0. One unprivileged `jerboad` runs with its own home and socket.
- **jerboa-bench and the test app:** built from `7be8dfbcdf174daf4ddb37425695e7a70195de49`, the v0.1.5 engine commit.
  - The test app (`cmd/jerboa-bench/testapp`) is one static Go HTTP server.
  - The harness packages it as a Jerboa image (128 MiB guest) and as a `FROM scratch` Docker image. It then checks that both hold the same binary (`BINARY VERIFIED true`).
- **Runs:** 30 measured runs per runtime after 3 warmups, shuffled together (seed 1). No run failed.
- **Statistics:** medians with a bootstrap 95% confidence interval.

```sh
jerboa-bench --jerboa jerboa --app-binary testapp \
  --runtime jerboa=jerboa,host=unix:///tmp/jb/jb.sock[,network=benchq],store=/tmp/jb/.jerboa/images \
  --runtime docker=docker \
  --runs 30 --warmup 3 --idle-sample 10s --load-duration 10s [--load-direct] --keep-going
```

| | Linux (`linux/`) | macOS (`mac/`) |
|---|---|---|
| Host | Intel Xeon E5-2620 (2012), 2 vCPU and 4 GB, a KVM guest itself, Ubuntu 26.04.1, kernel 7.0.0 | Apple M5, 10 cores, 16 GB, macOS 27.2.1 |
| Jerboa | Spark on KVM, VM on network `benchq` | Spark on Hypervisor.framework |
| Docker | Docker Engine 29.1.3 | Docker Desktop 4.95.0 (Engine 29.8.2), its Linux VM with 10 CPUs and 11.7 GiB: Apple Virtualization framework in `mac/`, Docker VMM in `mac-docker-vmm/` |

## Results (medians)

| | Linux: Jerboa | Linux: Docker | macOS: Jerboa | macOS: Docker (Apple VF) | macOS: Jerboa, 2nd run | macOS: Docker (Docker VMM) |
|---|---|---|---|---|---|---|
| `create_ms`: `run` returns | 66.6 | 1831.9 | 37.5 | 86.7 | 37.8 | 73.8 |
| `ready_ms`: first `200` from `/ready` through the published port, from the start of `run` | 479.1 | 1834.4 | 51.3 | 87.6 | 51.4 | 74.6 |
| `mem_ready_mib` / `mem_idle_mib` (after 10 s) | 15.9 / 15.9 | 1.6 / 1.5 | 42.0 / 42.5 | 6.0 / 6.0 | 42.0 / 42.5 | 6.0 / 5.9 |
| Image, logical | 71.0 MiB | 2.4 MiB | 71.0 MiB | 7.4 MiB | 71.0 MiB | 7.4 MiB |
| Image, allocated on disk | 5.7 MiB | — | 6.3 MiB | — | 6.3 MiB | — |
| Image, gzip / zstd | 2.6 / 2.0 MiB | 2.4 / 2.4 MiB | 2.4 / 1.8 MiB | 2.2 / 2.2 MiB | 2.4 / 1.8 MiB | 2.2 / 2.2 MiB |

The two Mac runs use the same commands, binaries, seed and settings; only Docker Desktop's virtual machine manager differs. Jerboa's figures hardly move between them, which bounds the run-to-run noise on this host.

The tables in `bench.txt` also have the stop, remove and HTTP load figures.

## Reading the numbers

- **Memory measures different boundaries.**
  - Jerboa: the resident memory of the Spark process, meaning the guest RAM it has touched (kernel included) plus the VMM.
  - Docker: the container's cgroup usage from `docker stats`, which leaves out the host kernel the container shares, and on macOS Docker Desktop's VM.

  Report the two together, not as one "memory" column.
- **Image size.**
  - A Jerboa image is a sparse disk image, so its logical size (71 MiB) is not what it takes on disk (about 6 MiB) or to download (about 2 MiB with zstd).
  - The Docker size is `docker image inspect`. Its compressed sizes are of `docker save`.
  - Docker Desktop's image store reports a larger logical size for the same `FROM scratch` image than Docker Engine on Linux.
- **macOS:** Docker Desktop runs every container inside one Linux VM that is already running, while Jerboa boots one VM per run. Comparisons from the Linux host are the ones to publish.
- **Linux host:** it is itself a VM on a 2012 CPU, where each guest exit is costly. That penalizes Jerboa's VMs and not Docker's containers.
- **`--load-direct`:** on Linux it produced figures only for Docker.
