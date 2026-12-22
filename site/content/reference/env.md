+++
title = "Environment variables"
weight = 73
description = "Every KEYSTONE_* variable, grouped by what it affects."
+++

The agent loads a `.env` file from its working directory at startup, before
anything else, so these can live there or in a systemd `EnvironmentFile`.

**A flag always wins over its environment variable.**

## Security

| Variable | Default | Effect |
|---|---|---|
| `KEYSTONE_API_TOKEN` | — | Bearer token for the HTTP API. Required for a non-loopback bind |
| `KEYSTONE_TRUST_BUNDLE` | — | PEM file of CAs used to verify artifact and recipe signatures |
| `KEYSTONE_LEAF_CERT` | — | Provisioned signing leaf certificate |
| `KEYSTONE_INSECURE_SKIP_VERIFY` | `false` | Disables mandatory artifact integrity. Development only |
| `KEYSTONE_ALLOW_NO_EKU_SIGNERS` | `false` | Transition only: accepts signing certificates with no extended key usage. Also honoured by `keystonectl verify` and by the self-update gate (`--verify-update`), which reads only the variable, not the flag |
| `KEYSTONE_MAX_REQUEST_BYTES` | 4 MiB | HTTP request body cap (413 on overflow) |
| `KEYSTONE_MAX_EXTRACT_BYTES` | 2 GiB | Cap on decompressed archive size, so a small archive cannot fill the disk |

## Artifacts

| Variable | Default | Effect |
|---|---|---|
| `KEYSTONE_ARTIFACT_CACHE_LIMIT_BYTES` | 2 GiB | Cache budget; oldest evicted first, never what the plan in force uses. Also bounds the versions `--keep-versions` keeps, oldest dropped first |
| `KEYSTONE_KEEP_VERSIONS` | `1` | `--keep-versions`: earlier versions of each component kept with their artifacts and working directories, so going back needs no network. `0` keeps none. A recipe's `[lifecycle.install] keep_versions` overrides it |
| `KEYSTONE_DELTA_MAX_BASE_BYTES` | 256 MiB | Largest artifact the delta path will attempt. Patching costs memory proportional to the artifact, so past this size downloading it is cheaper than reconstructing it. `0` disables the limit |
| `KEYSTONE_ARTIFACT_DOWNLOAD_TIMEOUT` | `30m` | Per-artifact download timeout. Accepts `5m`, `1h` |

## Lifecycle

| Variable | Default | Effect |
|---|---|---|
| `KEYSTONE_INSTALL_TIMEOUT` | `2m` | Bound on the install phase of a layer |
| `KEYSTONE_DEVICE_ID` | hostname | Device identity, used by the messaging adapters |

## Containers

| Variable | Default | Effect |
|---|---|---|
| `KEYSTONE_CONTAINERD_SOCKET` | `/run/containerd/containerd.sock` | containerd endpoint |
| `KEYSTONE_CONTAINERD_NAMESPACE` | `keystone` | containerd namespace. On a host where Docker runs on top of containerd, the images live in `moby`, not here — see [Containers]({{% relref "/internals/runners" %}}) |
| `KEYSTONE_CONTAINER_SNAPSHOTTER` | — | Snapshotter override (e.g. `native`, `overlayfs`) |
| `KEYSTONE_CONTAINER_REGISTRY` | — | Default registry for unqualified image names |
| `KEYSTONE_IMAGE_VOLUME_DIR` | — | Where image volumes are materialised |
| `KEYSTONE_CNI_CONF_DIR` | — | CNI configuration directory |
| `KEYSTONE_CNI_PLUGIN_DIRS` | — | CNI plugin search path |
| `KEYSTONE_CNI_NETNS_DIR` | — | CNI network namespace directory |

## Datasets

Datasets are declared per recipe, not by environment variable. What the agent
exports *to the component* (its process and, since v0.29.2, its install script)
is one variable per dataset:

| Variable | Value |
|---|---|
| `KEYSTONE_DATASET_<NAME>` | Absolute path to the dataset's `current` symlink |

The name is upper-cased with anything that is not a letter or digit replaced by
an underscore, so `cve-bundle` becomes `KEYSTONE_DATASET_CVE_BUNDLE`. The path
is absolute because a component runs with its own working directory. See
[datasets]({{% relref "/concepts/datasets" %}}).

## Clock

| Variable | Flag | Default |
|---|---|---|
| `KEYSTONE_CLOCK_POLICY` | `--clock-policy` | `high-water` |
| `KEYSTONE_CONTAINER_POLICY` | `--container-policy` | `permissive` |

`high-water` verifies certificates against the later of the system clock and the
agent's own evidence that time has passed — a mark persisted across restarts and
the binary's build timestamp. It is what lets a gateway with no RTC, whose clock
reads 1970 on first boot, accept a valid certificate instead of calling it "not
yet valid".

`strict` refuses to verify anything while the system clock is behind that
evidence. Under it a signature check fails with a retryable error (HTTP 503),
because the condition clears by itself once NTP runs.

There is deliberately no setting that ignores certificate expiry. Expiry is what
makes a compromised signer stop working on its own; `--insecure-skip-verify`
already exists for development.

## Periodic reconcile

Off unless you ask for it. See [reconcile and reuse]({{% relref "/concepts/reconcile-and-reuse" %}}).

| Variable | Flag | Default |
|---|---|---|
| `KEYSTONE_RECONCILE_INTERVAL` | `--reconcile-interval` | `0` (disabled) |
| `KEYSTONE_RECONCILE_JITTER` | `--reconcile-jitter` | 10% of the interval |

The jitter offset is derived from the device ID (`KEYSTONE_DEVICE_ID`, or the
hostname), not drawn at random, so a device lands in the same slot on every run
and a fleet still spreads across the window. Setting the jitter to `0`
explicitly is honoured — that is the right value for a single device.

## MQTT

Every MQTT flag has an environment equivalent, which is how you normally configure
it under systemd:

| Variable | Flag |
|---|---|
| `KEYSTONE_MQTT_BROKER` | `--mqtt-broker` |
| `KEYSTONE_MQTT_DEVICE_ID` | `--mqtt-device-id` |
| `KEYSTONE_MQTT_TENANT` | `--mqtt-tenant`: required with MQTT, unless an enrolment provides it |
| `KEYSTONE_MQTT_CLIENT_ID` | `--mqtt-client-id` |
| `KEYSTONE_MQTT_USER` / `KEYSTONE_MQTT_PASS` | `--mqtt-user` / `--mqtt-pass` |
| `KEYSTONE_MQTT_TLS_CERT` / `_KEY` / `_CA` | the matching `--mqtt-tls-*` |
| `KEYSTONE_ENROL_DIR` | `--enrol-dir`: the identity written by `keystone enrol`, which then provides the tenant and device ID above, and either the TLS files or, for a token identity, the user name and password. See [Device enrolment](../../security/enrolment/) |
| `KEYSTONE_MQTT_TLS_VERIFY` | `--mqtt-tls-verify` |
| `KEYSTONE_MQTT_QOS` | `--mqtt-qos` |
| `KEYSTONE_MQTT_COMMAND_DEDUPE_TTL` | `--mqtt-command-dedupe-ttl` |
| `KEYSTONE_MQTT_MAX_RECONNECT_WAIT` | `--mqtt-max-reconnect-wait` |
| `KEYSTONE_SELF_UPDATE_ROOT` | `--self-update-root` |
| `KEYSTONE_SELF_UPDATE_CONFIRM_TIMEOUT` | `--self-update-confirm-timeout` |
| `KEYSTONE_MQTT_STATE_INTERVAL` | `--mqtt-state-interval` |
| `KEYSTONE_MQTT_HEALTH_INTERVAL` | `--mqtt-health-interval` |

An invalid value (a non-numeric integer, an unparseable duration, a bad boolean) is
logged and ignored rather than crashing the agent — but check your logs, because
"ignored" means the default is in force.



## What components receive

Every component, health check and install, shutdown or reload hook inherits the
agent's environment, minus these:

- `KEYSTONE_MQTT_PASS` and `KEYSTONE_MQTT_TLS_KEY`, the agent's credentials to its
  control plane. Until v0.15 they were inherited too; a component that read them
  has to be given its own credentials, or ask for the device's with
  `device_identity`.
- `LD_PRELOAD`, `LD_LIBRARY_PATH` and `LD_AUDIT`, since v0.20.0: what the dynamic
  loader injects into a component, hooks run as root included, is not decided by
  whatever set them on the agent. A component that needs one declares it in
  `[lifecycle.run.exec.env]`, which is passed as declared.

A recipe with `device_identity = true` also receives:

| Variable | Value |
|---|---|
| `KEYSTONE_DEVICE_ID` / `KEYSTONE_TENANT` | the enrolled device ID and tenant |
| `KEYSTONE_DEVICE_TOKEN_FILE` / `KEYSTONE_DEVICE_IDENTITY_FILE` | token identity: paths of the token and of the server's answer |
| `KEYSTONE_DEVICE_CERT_FILE` / `KEYSTONE_DEVICE_KEY_FILE` / `KEYSTONE_DEVICE_BROKER_CA_FILE` | certificate identity: paths of the client certificate, its key and the broker CA |

See [Sharing the identity with a component](../../security/enrolment/#sharing-the-identity-with-a-component).

## keystonectl

The client reads three of its own, and they are the ones worth exporting for a
device you work on regularly. They are not part of the agent's `.env`.

| Variable | Flag | Default |
|---|---|---|
| `KEYSTONE_ADDR` | `--addr` | `http://127.0.0.1:8080` |
| `KEYSTONE_API_TOKEN` | `--token` | (none) |
| `KEYSTONE_SSH` | `--ssh` | (direct connection) |

```bash
export KEYSTONE_SSH=ops@edge-001:52022
export KEYSTONE_ADDR=http://127.0.0.1:9180   # resolved on the SSH host
keystonectl components
```

`KEYSTONE_API_TOKEN` is shared with the agent, which reads it as the token to
require. See [the CLI reference](../keystonectl/#reaching-an-agent-bound-to-loopback) for
what `--ssh` does and what it needs.
