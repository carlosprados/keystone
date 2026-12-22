+++
title = "A CogniX sidecar with signed models"
weight = 257
description = "cognix serve next to another component, one recipe for arm64 and amd64, and each model delivered as a signed dataset that is reloaded without a restart."
+++

A device runs `cognix serve` beside the component that asks it for verdicts, and
reaches it over a unix socket. The models change far more often than the server,
so they do not travel with it. **Each model is a dataset**: signed, versioned,
fetched on its own schedule and swapped in with a reload. The server is a
component like any other.

This page puts together four things documented elsewhere:

- [artifacts per architecture](../../concepts/recipes/#one-recipe-for-several-architectures);
- [datasets](../../concepts/datasets/);
- the reload hook;
- a health check that works over a socket.

The CogniX side, meaning what `serve` reads and how it reloads, is as CogniX
documents it. Names, URLs and versions here are illustrative.

## What goes where

| Piece | How it reaches the device | Changes |
|---|---|---|
| `cognix` and `libonnxruntime` | artifact, one per architecture | with a CogniX release |
| each model (one bundle per domain) | dataset, signed manifest | whenever it is retrained |
| the bundle tree `serve` reads | built by the component at start, out of links | never: the links follow each dataset |

`cognix serve --bundles <root>` reads a **flat** tree. Each child of the root is
one domain whose directory holds `manifest.json`, or `bundle/manifest.json`. The
feature and the domain name come from that manifest, not from the path, so the
child's name is free.

A dataset lives at a fixed path of its own, `runtime/datasets/<name>/current`, a
symlink to its active version. The tree is therefore a directory of links, one per
dataset, each pointing at that dataset's `current`. CogniX resolves every child
again on each reload, so a swapped `current` is picked up with no change to the
tree.

## Publish a model

A model is a bundle directory: `manifest.json`, its featurizer, `payload.schema.json`,
the model file it names and, optionally, `samples/`. Tar the directory's
*contents*, so the manifest lands at the root of the dataset's version:

```bash
tar -cf rhythm-line1-2026-12-22.tar -C bundles/rhythm-line1 .

keystonectl manifest new \
  --name rhythm-line1 \
  --version 2026-12-22.1 \
  --published 2026-12-22T09:00:00Z \
  --uri https://hub.plant.local/models/rhythm-line1-2026-12-22.tar \
  rhythm-line1-2026-12-22.tar
keystonectl manifest sign --key signer.key --cert signer.pem rhythm-line1.manifest.toml
```

Publish the tar, the manifest and its `.sig` at the URLs the recipe names. A bundle
carries no version of its own (it has `created_at` and its provenance), so the
manifest's `version` is the model's version. The device refuses a manifest that is
not newer than the one it has, which is what stops an old model from being
replayed.

## The recipe

```toml
[metadata]
name = "com.acme.cognix"
version = "0.9.0"

# The server and its ONNX runtime, built for each architecture. Each tarball
# holds ./cognix and ./lib/libonnxruntime.so*.
[[artifacts]]
uri     = "https://hub.plant.local/cognix/cognix-0.9.0-linux-arm64.tar.gz"
sha256  = "…"
sig_uri = "https://hub.plant.local/cognix/cognix-0.9.0-linux-arm64.tar.gz.sig"
arch    = "arm64"
unpack  = true

[[artifacts]]
uri     = "https://hub.plant.local/cognix/cognix-0.9.0-linux-amd64.tar.gz"
sha256  = "…"
sig_uri = "https://hub.plant.local/cognix/cognix-0.9.0-linux-amd64.tar.gz.sig"
arch    = "amd64"
unpack  = true

# One dataset per model. KEYSTONE_DATASET_RHYTHM_LINE1 and
# KEYSTONE_DATASET_ANOMALY_PRESS point at each one's current version.
[[datasets]]
name     = "rhythm-line1"
manifest = "https://hub.plant.local/models/rhythm-line1.manifest.toml"
cert_uri = "https://hub.plant.local/signer.pem"
refresh  = "1h"
keep     = 2

[[datasets]]
name     = "anomaly-press"
manifest = "https://hub.plant.local/models/anomaly-press.manifest.toml"
cert_uri = "https://hub.plant.local/signer.pem"
refresh  = "1h"
keep     = 2

[lifecycle.run]
type = "process"
restart_policy = "always"

# The tree is built at start, not in the install script, because agents
# before v0.29.2 give the KEYSTONE_DATASET_* variables to the running
# component only. exec keeps cognix as the process the agent supervises.
[lifecycle.run.exec]
command = "/bin/sh"
args = ["-c", """
set -eu
mkdir -p bundles
ln -sfn "$KEYSTONE_DATASET_RHYTHM_LINE1" bundles/rhythm-line1
ln -sfn "$KEYSTONE_DATASET_ANOMALY_PRESS" bundles/anomaly-press
export LD_LIBRARY_PATH="$PWD/lib"
exec ./cognix serve --bundles bundles --addr unix:///run/cognix/cognix.sock
"""]

# /healthz answers without credentials, even with no bundle loaded.
[lifecycle.run.health]
exec     = ["curl", "-fsS", "--unix-socket", "/run/cognix/cognix.sock", "http://cognix/healthz"]
interval = "10s"

# Every model refresh swaps a link target; this tells serve to look again.
[lifecycle.reload]
script = "curl -fsS -X POST --unix-socket /run/cognix/cognix.sock http://cognix/admin/reload"
grace  = "30s"
```

What each part does on the device:

- **`arch`.** The arm64 device installs the arm64 tarball and the amd64 one the
  amd64 tarball, from the same recipe. A device of a third architecture fails the
  apply and the error names the two the recipe has.
- **`LD_LIBRARY_PATH`.** The server is not static: it loads `libonnxruntime` for the
  device's architecture and C library. Setting the path in the shell, from `$PWD`,
  makes it absolute. `[lifecycle.run.exec.env]` takes values verbatim, so the same
  line there would stay relative.
- **The links.** They are recreated on every start, so adding a dataset to the
  recipe and a line to the script is all a new model needs.
- **The reload.** It runs after each `current` swap. If no health probe that starts
  after the reload succeeds within `grace`, the agent puts the previous model back
  and reloads again. A bundle that does not build keeps its old engine on the
  CogniX side as well, and `GET /domains` lists it as `failed`.

## Next to another component

A plan is the device's whole state: a plan that names only the other component
stops this one. Give the plan both:

```toml
[[components]]
name   = "cognix"
recipe = "com.acme.cognix:0.9.0"

[[components]]
name   = "collector"
recipe = "com.acme.collector:2.1.0"
```

## Limits

- **The socket's directory.** `/run/cognix` must exist and be writable by the user
  the component runs as. Create it with systemd's `RuntimeDirectory=` or a
  `tmpfiles.d` entry; the component cannot create it under `/run` without
  privileges. The client reads the same path.
- **No authentication by default.** `cognix serve` starts open when `--auth` is not
  given. The socket's mode (`--socket-mode`, `0600` by default) is then the only
  thing keeping other local users out. With `--auth apikey`, `/admin/reload` needs
  the operator's key, and the reload script has to send it.
- **A reload is global.** `POST /admin/reload` looks at every domain. Domains whose
  bytes did not change keep their engine, but there is no per-domain reload.
- **`curl` on the device.** Both the health check and the reload use it. Without
  it, any HTTP client that speaks over a unix socket does the same job.
- **The C library.** `arch` does not tell glibc from musl. A device that differs
  only in its C library needs a recipe of its own.
