---
layout: default
title: Linux ARM64 images on macOS
description: "Build and import Linux ARM64 unikernel images on Apple Silicon Macs."
nav_order: 11
nav_exclude: true
---

# Linux ARM64 images on macOS

All official `jerboa/*` images publish both `linux/amd64` and `linux/arm64`,
so on Apple Silicon Macs `jerboa pull`, `jerboa run`, and `jerboa build` with
`from` work out of the box on Hypervisor.framework with Spark.

The guest program must be a Linux ARM64 ELF, not a native macOS Mach-O binary.

## Build from source or a prebuilt ELF

```sh
# Go / Rust / Node / Python projects cross-build automatically for linux/arm64:
jerboa build . --name myservice

# Or build a static Linux ARM64 ELF yourself:
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o myservice ./cmd/service
jerboa build ./myservice --name myservice
```

## Layer on top of an official base image

```toml
from = "jerboa/python:3.12"

[[copy]]
src = "config.json"
dst = "/etc/app/config.json"
```

```sh
jerboa build . --name myapp
```

## Import from a Linux ARM64 Docker image

```sh
jerboa import redis:7.2 --name redis:7.2 \
  --platform linux/arm64 --file /usr/local/bin/redis-server
jerboa run redis:7.2 -p 6379:6379
```

`jerboa import` extracts the program ELF and its full shared-library closure
directly from the container filesystem (without running `ldd` inside the image)
and builds a runnable Jerboa image in the daemon's local store.
