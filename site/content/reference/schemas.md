+++
title = "Recipe and plan schema"
weight = 75
description = "Every field, its type and its default, in one place."
+++

Both are TOML, and both are validated against a schema on load — invalid input is
rejected, not best-effort parsed. This page is the field list; if you want the
syntax itself — which tables repeat, what the dots mean, and which mistakes the
parser stays quiet about — read the [TOML cheat sheet](../toml/) first.

## Plan

```toml
[[components]]
name = "api"                       # string, required, unique in the plan
recipe = "recipes/api.toml"        # path to a TOML file, or "name:version" from the store
```

That is the entire plan schema. Everything else is in the recipe.

## Recipe

### `[metadata]`

| Field | Type | Required | Notes |
|---|---|---|---|
| `name` | string | yes | Reverse-DNS by convention. Part of the recipe identity |
| `version` | string | yes | Semver. Part of the recipe identity |
| `description` | string | no | |
| `publisher` | string | no | |
| `type` | string | no | Reserved |

### `[[artifacts]]`

| Field | Type | Default | Notes |
|---|---|---|---|
| `uri` | string | — | Where to download from: `https://`, `http://`, or `file:///absolute/path` for a file already on the device |
| `sha256` | string | — | Mandatory unless `--insecure-skip-verify` |
| `sig_uri` | string | `<uri>.sig` | Detached signature |
| `cert_uri` | string | — | Leaf certificate, if not provisioned on the device |
| `unpack` | bool | `false` | Extract into the working directory. Without it, the file is placed there as a hard link to the cached copy |
| `github_token` | string | — | Sets `Authorization` for private GitHub assets |
| `headers` | table | — | Extra HTTP headers for this download |
| `delta` | table | — | Opt into patching instead of downloading — see below |
| `arch` | string | — | Install only on devices of this architecture, in Go's names (`amd64`, `arm64`, `arm`). Absent: every device. A recipe that names architectures, none of them the device's, fails the apply. See [One recipe for several architectures](../../concepts/recipes/#one-recipe-for-several-architectures) |

### `[artifacts.delta]`

Optional. Absent means the artifact is always downloaded whole, which is what every
recipe written before this field does.

| Field | Type | Default | Notes |
|---|---|---|---|
| `server` | string | — | Base URL of a delta server. Required. The patch URL is derived: `{server}/delta/{base sha256}/{sha256}` |
| `sha256` | string | — | Digest of the **uncompressed** archive after patching. Required — it is what the result is verified against |
| `format` | string | `bsdiff+zstd` | Patch encoding. An unrecognised value is not an error: the agent logs it and downloads the whole artifact |

Requires `unpack = true`. Every failure falls back to the full download rather than
failing the apply. See [Artifacts](../../internals/artifacts/#delta-downloads) for
the trust model, the measured savings and the current limits.

### `[lifecycle.install]`

| Field | Type | Default | Notes |
|---|---|---|---|
| `script` | string | — | Shell, run once in the working directory, and again if the script changes |
| `require_privilege` | bool | `false` | Declares that it needs privilege |
| `keep_versions` | integer ≥ 0 | `--keep-versions` | Earlier versions of this recipe kept on the device besides the running one. Overrides the agent's setting for this recipe; `0` keeps none |

### `[lifecycle.run]`

| Field | Type | Default | Notes |
|---|---|---|---|
| `type` | string | `process` | `process` or `container` |
| `restart_policy` | string | `always` | `always`, `on-failure`, `never` |
| `max_retries` | int | `5` for always/on-failure | Terminal once exhausted |
| `device_identity` | bool | `false` | Processes only. Passes the device's enrolled identity as `KEYSTONE_DEVICE_*` paths; refused on an agent without `--enrol-dir`. See [Device enrolment](../../security/enrolment/#sharing-the-identity-with-a-component) |

### `[lifecycle.run.exec]` — process components, and a container's command

| Field | Type | Default | Notes |
|---|---|---|---|
| `command` | string | — | Required when the block is present. `./x` is relative to the working directory. For a container, the first word of the command that replaces the image's `CMD` |
| `args` | string list | — | For a container, the rest of that command |
| `working_dir` | string | component workdir | Processes only: refused on a container, whose image sets its working directory |
| `env` | table | — | Processes only: refused on a container, which takes `[lifecycle.run.container.env]` |

### `[lifecycle.run.security]` — process components

| Field | Type | Default | Notes |
|---|---|---|---|
| `user` | string | agent's user | `"user"`, `"uid"`, `"user:group"`, `"uid:gid"` |
| `no_new_privileges` | bool | `false` | `PR_SET_NO_NEW_PRIVS` |
| `capabilities` | string list | *absent* | Allow-list. `[]` means none; omitted means unchanged |

### `[lifecycle.run.container]` — container components

| Field | Type | Default | Notes |
|---|---|---|---|
| `image` | string | — | Required |
| `runtime` | string | `auto` | `auto`, `containerd`, `cli`, `nerdctl`, `docker`, `podman` |
| `pull_policy` | string | `if-not-present` | `always`, `never`, `if-not-present` |
| `network_mode` | string | `bridge` | `host`, `bridge`, `none`, or the name of a user-defined network (CLI runtimes only) |
| `network_aliases` | string list | *the component name* | DNS names the container answers to on a user-defined network. Refused on `runtime = "containerd"` |
| `user` | string | — | `uid:gid` inside the container |
| `privileged` | bool | `false` | |
| `hostname` | string | — | |
| `env`, `labels` | table | — | |

`[[lifecycle.run.container.mounts]]`: `source`, `target`, `type`
(`bind`/`volume`/`tmpfs`), `read_only`.

`[[lifecycle.run.container.ports]]`: `host_ip`, `host_port`, `container_port`,
`protocol`.

`[lifecycle.run.container.resources]`: `memory_mb`, `memory_swap`, `cpu_shares`,
`cpu_quota`, `cpu_period`, `pids_limit`. All applied under containerd and the CLI
runtimes. `memory_swap` is MB of memory plus swap (`-1` unlimited) and needs
`memory_mb`; `cpu_period` defaults to 100000 µs and needs `cpu_quota`. A recipe
breaking either rule is refused.

### `[lifecycle.run.state]`

| Field | Type | Default | Notes |
|---|---|---|---|
| `version` | int | *absent* | The state version this build requires. Absent and `0` are different: `0` is state before the first migration. A rollback to a plan declaring a lower number for the same component is refused — see [rollback]({{% relref "/concepts/plans" %}}) |

### `[lifecycle.run.health]`

| Field | Type | Default | Notes |
|---|---|---|---|
| `check` | string | — | `http://…` or `https://…` (2xx only), `tcp://…`, `cmd:…` (runs through `/bin/sh -c`) |
| `exec` | string list | — | argv run directly, no shell. Mutually exclusive with `check` |
| `interval` | duration | `10s` | |
| `timeout` | duration | `3s` | |
| `failure_threshold` | int | `3` | |
| `stable_for` | duration | — | After the plan is up, how long a component this apply started must stay up and healthy before the apply succeeds; failing it rolls back. Empty: no window. See [staying healthy after ready]({{% relref "/concepts/recipes#staying-healthy-after-ready" %}}) |

### `[[datasets]]`

Data the agent keeps fresh without restarting the component. See
[datasets]({{% relref "/concepts/datasets" %}}).

| Field | Type | Default | Notes |
|---|---|---|---|
| `name` | string | — | Required. Becomes a directory and `KEYSTONE_DATASET_<NAME>`; same allow-list as a recipe name |
| `manifest` | string | — | Required. URL, `file:///absolute/path` or plain local path of the signed manifest naming the current version |
| `sig_uri` | string | `<manifest>.sig` | Detached signature of the manifest |
| `cert_uri` | string | `KEYSTONE_LEAF_CERT` | Signing certificate |
| `refresh` | duration | `24h` | How often to look. Minimum 1m — a dataset is not a poll loop |
| `max_age` | duration | 3 × `refresh` | Past this the dataset reports stale |
| `keep` | integer | `2` | Versions retained. Minimum 2: below that there is no rollback target |
| `required` | boolean | `true` | Whether a component may start without it |
| `headers` | table | — | Extra HTTP headers, for a hub behind auth |

### `[lifecycle.reload]`

How a component is told its data changed, instead of being restarted.

| Field | Type | Notes |
|---|---|---|
| `signal` | string | `SIGHUP`, `SIGUSR1` or `SIGUSR2`. Process components only — a container has no PID to signal, and declaring it on one is rejected |
| `script` | string | Run instead of a signal, from the working directory. This is how a container reloads |
| `grace` | duration | How long the component has to prove it survived. Default `30s`. With a health check, never less than two health check intervals plus its `timeout`: the verdict is a probe that started after the reload |

Signals are an allow-list on purpose: a reload is meant to make a component
reread a file, and `SIGKILL` would turn "your data changed" into an outage.

### `[lifecycle.shutdown]`

| Field | Type | Notes |
|---|---|---|
| `script` | string | Best-effort hook on stop |

### `[resources]`

| Field | Type | Enforced | Notes |
|---|---|---|---|
| `open_files` | uint | yes | `RLIMIT_NOFILE`, set on the component's process |
| `memory_limit` | string | — | **Refused.** Use `[lifecycle.run.container.resources] memory_mb` |
| `cpu_quota` | int | — | **Refused.** Use `[lifecycle.run.container.resources] cpu_quota` |

### `[[dependencies]]`

| Field | Type | Default | Notes |
|---|---|---|---|
| `name` | string | — | Another recipe's `metadata.name` |
| `version` | string | any | Semver constraint |
| `type` | string | `hard` | `hard`, `soft`, `ordering` |

## Validating before you deploy

```bash
curl -X POST --data-binary @plan.toml "localhost:8080/v1/plan/apply?dry=true"
```

A dry run loads and validates every recipe, verifies signatures and computes the
reconcile plan — without installing or starting anything. It also rejects any key
the agent does not recognise, which a real apply tolerates on purpose so that a
recipe can outrun the agents it is published to. The
[TOML cheat sheet](../toml/#traps) has that trade in full.
