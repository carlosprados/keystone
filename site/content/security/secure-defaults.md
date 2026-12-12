+++
title = "Secure by default"
weight = 41
description = "What is locked down out of the box, and the one escape hatch."
+++

The defaults assume a hostile network and an unattended device. Nothing needs to be
switched on to be safe; things need to be switched *off* to be convenient.

{{% notice style="primary" title="Like you're five" %}}
The toy box is locked. It only opens for a note that has your signature on it, and
only if the note came through the little slot at the front — not through the window.
{{% /notice %}}

## Controls at a glance

| Surface | Control | Default |
|---|---|---|
| HTTP bind | Loopback only; a non-loopback address **requires** a token | secure |
| HTTP auth | Bearer token, constant-time compare, `/healthz` and `/readyz` exempt | on when a token is set |
| Plan submission | Content upload only; a remote `planPath` is rejected | secure |
| Request size | Capped, 413 on overflow (4 MiB default) | secure |
| Slowloris | Read/header/idle timeouts set | secure |
| Artifact integrity | SHA-256 **and** detached signature, mandatory | fail-closed |
| Recipe integrity | File-loaded recipes need a valid signature before any hook runs | fail-closed |
| Archive extraction | Zip-slip containment, setuid/world-write stripping, size cap | secure |
| Recipe name/version | Allow-list validated, no path traversal | secure |
| Schema | Recipe and plan schemas enforced, not best-effort | secure |
| Process privileges | Per-component user, capability allow-list, `no_new_privileges` | inherits the agent unless declared |

## Fail-closed, everywhere

The recurring rule: **when a security control cannot be applied, the operation
fails**. It never degrades to the insecure path with a warning.

- An artifact whose signature does not verify fails the apply — on the restart path
  too, not just the first install.
- A recipe file without a valid signature is refused *before* its install hook runs,
  because that hook is arbitrary shell.
- A privilege restriction that cannot be enforced refuses to start the component,
  rather than running it unconfined.

Warnings get ignored; failures get fixed.

```mermaid
flowchart TB
    A["a control cannot be applied"] --> B{"fail, or continue<br/>with a warning?"}
    B -- "warning" --> W["a workload runs unverified<br/>and nobody notices"]
    B -- "fail" --> F["the component does not start<br/>and someone fixes it"]
```

Keystone always takes the right-hand branch.


## The one escape hatch

```bash
keystone --insecure-skip-verify          # or KEYSTONE_INSECURE_SKIP_VERIFY=true
```

Disables the mandatory artifact integrity policy. It logs, at startup, every time:

```
[agent] WARNING: artifact integrity verification is DISABLED
(--insecure-skip-verify); downloaded artifacts are NOT authenticated.
Do not use in production.
```

Use it for local development and demos. It does not disable recipe signature
checking on file-loaded recipes, and it does not open the HTTP API.

## Threat model in one paragraph

Keystone assumes the **artifact store and the network are untrusted**: anything
downloaded must prove its origin cryptographically, and so must anything installed
from a `file:///` path, which is treated as a download from removable media and
not as the trusted local filesystem. It assumes the **control plane
is authenticated** — by a token over HTTP, or by broker ACLs and TLS for
MQTT. It assumes the **local filesystem is trusted**: whoever can write
`runtime/state` or the recipe store already owns the device. And it assumes
**components are semi-trusted**: they can be confined, but Keystone is not a
sandbox — a determined workload with capabilities can still hurt the host.

## Containers that reach into the host

A container recipe can ask for the host itself: `privileged = true`,
`network_mode = "host"`, or a bind mount that hands over the host's control.
`--container-policy` (or `KEYSTONE_CONTAINER_POLICY`), since v0.21.0, decides
what the agent does with one:

| Value | At an apply | At a component start |
|---|---|---|
| `permissive` (default) | Runs it, logs `[agent] WARNING component … reaches into the host: …` and counts it in `keystone_container_host_access_total{outcome="allowed"}` | Runs it |
| `strict` | Refused as invalid input before anything stops, naming what reached the host; a dry run shows it | Refused, so a plan applied under `permissive` does not come back after a restart under `strict` |

The default is `permissive` because such recipes exist for good reasons (a
device manager, a network probe) and refusing them would break deployments that
work today. Set `strict` on devices whose recipes have no business there, and
alert on the counter elsewhere.

A bind mount counts when its source (after `${VAR}` expansion) is:

- `/`, or anything under `/etc`, `/root`, `/boot`, a runtime's socket or store
  (`/var/run/docker.sock`, `/run/containerd`, `/run/podman`, `/var/lib/docker`,
  `/var/lib/containerd`), read-only or not;
- except, read-only, `/etc/localtime`, `/etc/timezone`, `/etc/hostname`,
  `/etc/hosts`, `/etc/resolv.conf` and `/etc/machine-id`;
- `/dev` as a whole, or a node giving raw memory or storage (`/dev/mem`,
  `/dev/sd*`, `/dev/mmcblk*`, `/dev/nvme*`…). A single serial port, I2C bus or
  GPIO chip does not count;
- `/proc` or `/sys` as a whole, or anything under them mounted writable.

Volumes and `tmpfs` mounts never count. The list is about the host; it does not
judge the image.

## Known limitations

Honest list, tracked as follow-ups:

- **Container confinement**: `--container-policy=strict` refuses containers that
  reach into the host, but it is opt-in, and nothing confines a container beyond
  what its recipe declares.
- **State snapshot integrity**: the snapshot in `runtime/state` is written
  owner-only (`0600`, since v0.20.0) and is not signed. Since v0.21.0 each PID
  in it is pinned to its process (boot ID and start time), so a stale or edited
  PID cannot make the agent signal or adopt a process it did not start; the rest
  of the snapshot is trusted as written. Signing it would add little: the key
  would sit with the agent's user, who can already rewrite the file.

Closed in v0.20.0: the dynamic loader's variables (`LD_PRELOAD`,
`LD_LIBRARY_PATH`, `LD_AUDIT`) set on the agent are no longer inherited by
components. One a recipe declares in `[lifecycle.run.exec.env]` is passed as
declared: a recipe already chooses the command it runs, so it gains nothing from
it.

Treat the device's local filesystem and your broker ACLs as part of the trust
boundary until these close.
