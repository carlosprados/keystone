+++
title = "Recipes"
weight = 21
description = "The complete recipe format, field by field."
+++

A recipe describes **one piece of software**: where to get it, how to install it,
how to run it, how to tell whether it is healthy, and what it needs from other
components.

This page is about what the fields mean. If the TOML itself is what you are
fighting — why `[[artifacts]]` has two brackets, or why a misspelled field does
not raise an error — start with the
[TOML cheat sheet](../../reference/toml/).

```mermaid
flowchart LR
    R["recipe"] --> M["metadata"]
    R --> A["artifacts"]
    R --> I["lifecycle.install"]
    R --> RUN["lifecycle.run"]
    R --> D["dependencies"]
    RUN --> S["run.security"]
    RUN --> H["run.health"]
```


{{% notice style="primary" title="Like you're five" %}}
A recipe is a cooking recipe. It says what to buy (artifacts), how to prepare it
(install), how to cook it (run), how to tell it is done (health), and what else
must be ready first (dependencies).
{{% /notice %}}

## Metadata

```toml
[metadata]
name = "com.acme.api"        # required, unique; reverse-DNS is the convention
version = "1.4.0"            # required, semver
description = "Acme HTTP API"
publisher = "Acme Ltd"
type = ""                     # reserved
```

`name` and `version` together are the recipe's **identity**. Keystone uses that
identity, plus a digest of the file, to decide whether a component changed when you
re-apply a plan.

## Artifacts

Files to download before the component can run.

```toml
[[artifacts]]
uri = "https://downloads.acme.com/api-1.4.0.tar.gz"
sha256 = "9f2c8b1e…"                                     # required
sig_uri = "https://downloads.acme.com/api-1.4.0.tar.gz.sig"
cert_uri = "https://downloads.acme.com/signing-leaf.pem" # optional
unpack = true                                            # extract into the workdir
github_token = ""                                        # for private GitHub assets

[artifacts.headers]
Accept = "application/octet-stream"
```

Downloads resume, retry with backoff, and are cached under
`runtime/artifacts/<name>/<version>/`. **Both the SHA-256 and the signature are
mandatory** unless the agent runs with `--insecure-skip-verify`. Details in
[Artifacts](../../internals/artifacts/).

### Installing without network

`file:///absolute/path` installs from a file already on the device: removable
media, or a directory an installer left. It works for `uri`, `sig_uri` and
`cert_uri` alike.

```toml
[[artifacts]]
uri = "file:///media/usb/api-1.4.0.tar.gz"
sha256 = "9f2c8b1e…"
sig_uri = "file:///media/usb/api-1.4.0.tar.gz.sig"
unpack = true
```

The transport changes, the trust does not: the sha256 and the signature are
required and checked exactly as for a download. The file is copied into the
cache, never linked, so a stick that is changed or removed afterwards cannot
change what was verified. Only the absolute, clean form is accepted: a host
(`file://server/…`), a relative path, `..`, a query or a fragment is refused
when the recipe loads. A missing or unreadable file fails the install at once,
without the retries a download gets.

Without `unpack`, the file appears in the working directory under its name, as a
hard link to the cached copy. Treat it as read-only: an install hook or a
component that needs to change it copies it out first. Writing into it in place
changes the cache too: the next start downloads the artifact again if the recipe
declares its `sha256`, and keeps the changed file if it does not.

### One recipe for several architectures

An artifact with `arch` is installed only on devices of that architecture. One
recipe then serves a mixed fleet:

```toml
[[artifacts]]
uri = "https://downloads.acme.com/api-1.4.0-linux-arm64.tar.gz"
sha256 = "…"
arch = "arm64"
unpack = true

[[artifacts]]
uri = "https://downloads.acme.com/api-1.4.0-linux-amd64.tar.gz"
sha256 = "…"
arch = "amd64"
unpack = true

[[artifacts]]
uri = "https://downloads.acme.com/api-config-1.4.0.tar.gz"   # every device
sha256 = "…"
unpack = true
```

An artifact without `arch` goes to every device. The architecture is the one the
agent was built for, in Go's names: `amd64`, `arm64`, `arm` (armv7), `386`,
`riscv64` and the rest of what Go builds for Linux. The kernel's names are refused,
with the right one in the message: `uname -m` says `aarch64` where Go says `arm64`,
and taken at its word that would match no device.

When a recipe names architectures and none of them is the device's, the apply fails
and the error lists the ones the recipe has. Installing only the artifacts without
`arch` would start the component without its binary.

The selection happens when the agent loads the recipe, so what it records for the
working directory, the cache it keeps and what a dry run reports are all about this
device's artifacts. It does not cover the C library: an artifact built against glibc
is still installed on a musl device of the same architecture.

### Patching instead of downloading

On a slow or metered link, an artifact can be updated by patching the version the
device already has:

```toml
[[artifacts]]
uri = "https://downloads.acme.com/api-1.4.0.tar.gz"   # unchanged, still the fallback
sha256 = "9f2c8b1e…"
unpack = true

[artifacts.delta]
server = "https://ota.acme.com"   # a delta server
sha256 = "4a71d0c3…"              # digest of the archive, uncompressed, after patching
```

Between two adjacent Keystone releases that turns a 13.4 MB download into 1.0 MB.
The saving is not fixed — a release that changes the Go toolchain is nearer 6 MB.

The block is optional and additive:

- **Nothing else changes.** The publisher keeps publishing the same `.tar.gz`; the
  patch is computed over its uncompressed form, which only exists on the device.
- **It always falls back.** First install, no patch on the server, a patch that
  does not apply, a digest that does not match — all of them download the whole
  artifact instead of failing the apply.
- **It is safe to roll out gradually.** An agent older than this field ignores it
  and downloads normally, so a recipe carrying a delta block can go to a fleet of
  mixed agent versions without coordinating an upgrade.

The `sha256` inside the block is what the patched result is checked against, and it
is trusted because the recipe itself is signed. How that changes who attests to the
bytes, and the current limits, are in
[Artifacts](../../internals/artifacts/#delta-downloads).

## Lifecycle: install

```toml
[lifecycle.install]
script = "chmod +x ./api && ./api --migrate"
require_privilege = false
keep_versions = 2   # optional; overrides --keep-versions for this recipe
```

A shell script run once in the component's working directory
(`runtime/components/<name>/<version>/`). A marker file makes it idempotent: it
will not run again on the next apply unless the version changes, the artifacts
do, or the script does.

The marker records the sha256 of the script that ran. A recipe republished under
the same version with a corrected install script runs the new script, in the same
working directory, on its next start. Before v0.26.0 the marker held only a date:
the corrected script never ran, and the component started without whatever it was
meant to set up. A marker from an earlier agent names no script and counts as
installed, so an agent upgrade does not run every install script again; a
component stuck behind one needs its working directory removed, or a new version.

An install script still running when the agent shuts down is killed together
with anything it started, and records no marker: the next start runs it again.
An artifact download cut short the same way keeps what it had fetched, and the
next start resumes it.

A version name is not an identity: the working directory records the sha256 of
every artifact it was installed from. A build republished under the same version
with a different sha256 empties it, and the install starts over: artifacts
unpacked again, install script run again. Before v0.23.0 the new archive was
downloaded but not unpacked, and the old binary kept running. A working directory
from an earlier agent carries no record; it is kept as it is and recorded by its
next install. With `--insecure-skip-verify` an artifact may declare no sha256, and
then there is nothing to compare.

The working directory belongs to one version. A new version starts in a fresh
one, and the first successful apply that no longer runs a version removes its
directory, unless `--keep-versions` keeps it (one earlier version by default:
see [Keeping earlier versions](../../internals/artifacts/#keeping-earlier-versions)).
`keep_versions` sets that number for this recipe alone: `0` for a 300 MB build
whose old versions the flash cannot hold, `3` for a 1 MB script that costs
nothing to keep. Without it the recipe follows the agent's `--keep-versions`.
Data that must outlive an update (a database, a device's state)
belongs at an absolute path outside `runtime/components`, not in the working
directory.

## Lifecycle: run

```toml
[lifecycle.run]
type = "process"              # "process" (default) or "container"
restart_policy = "always"     # "always" | "on-failure" | "never"
max_retries = 5               # 0 = the default of 5 for always/on-failure

[lifecycle.run.exec]
command = "./api"             # "./" is relative to the working directory
args = ["--port", "8080"]
working_dir = ""              # defaults to the component workdir

[lifecycle.run.exec.env]
LOG_LEVEL = "info"
```

`device_identity = true` gives the component, and its install and shutdown hooks,
the device's enrolled identity: `KEYSTONE_DEVICE_ID`, `KEYSTONE_TENANT` and the
paths of the credential files, never their contents. It is for a component that
connects to the same broker as the agent, such as an updater, and needs no identity
of its own. Processes only, on an agent started with `--enrol-dir`; anywhere else
the apply is refused. See
[Sharing the identity with a component](../../security/enrolment/#sharing-the-identity-with-a-component).

Every component, health check and hook inherits the agent's environment **except**
`KEYSTONE_MQTT_PASS` and `KEYSTONE_MQTT_TLS_KEY`, the agent's own credentials to its
control plane, and the loader's `LD_PRELOAD`, `LD_LIBRARY_PATH` and `LD_AUDIT`. A
component that needs `LD_LIBRARY_PATH` declares it in `[lifecycle.run.exec.env]`.

Restart policies:

| Policy | Behaviour |
|---|---|
| `always` | Restart on any exit, and also when the health probe fails past its threshold |
| `on-failure` | Restart only on a non-zero exit. A clean exit is left alone (the component becomes `stopped`) |
| `never` | Never restart |

Restarts back off exponentially (1 s doubling to 60 s, ±25 % jitter) so a
crash-looping component cannot saturate the device.

## Lifecycle: run, in a container

```toml
[lifecycle.run]
type = "container"

[lifecycle.run.container]
image = "docker.io/library/nginx:1.27"
runtime = "auto"             # auto | containerd | cli | nerdctl | docker | podman
pull_policy = "if-not-present"
network_mode = "bridge"
user = "1000:1000"
privileged = false
hostname = "web"

[[lifecycle.run.container.mounts]]
source = "/srv/www"
target = "/usr/share/nginx/html"
read_only = true

[[lifecycle.run.container.ports]]
host_port = 8080
container_port = 80

[lifecycle.run.container.resources]
memory_mb = 256
cpu_quota = 50000
pids_limit = 128
```

See [Containers](../../internals/runners/) for how the runtime is chosen.

`privileged = true`, `network_mode = "host"` and bind mounts of host control
paths (`/etc`, a runtime socket, a disk) run with a warning by default and are
refused by an agent started with `--container-policy=strict`; see
[Containers that reach into the host]({{% relref "/security/secure-defaults#containers-that-reach-into-the-host" %}}).

To run something other than the image's default command, add
`[lifecycle.run.exec]`. As with `docker run IMAGE CMD…`, `command` and `args`
replace the image's `CMD` and keep its `ENTRYPOINT`, under containerd and the CLI
alike:

```toml
[lifecycle.run.exec]
command = "sleep"
args = ["300"]
```

For an image with an `ENTRYPOINT`, that means `command` is its first argument
(`command = "--port"`, `args = ["8080"]`). `exec.env` and `exec.working_dir` do
not reach a container and are refused: use `[lifecycle.run.container.env]`.

### Reaching another component by name

A container started by Keystone is named `keystone-<component>-<timestamp>`.
The timestamp is there so a restart never collides with a container still being
removed, which also means the container name is useless as an address: it is
different on every start.

The stable name is the **network alias**, and by default it is the component
name — the same thing a compose service name gives you:

```toml
# component "solver-service"
[lifecycle.run.container]
image        = "registry.example.net:5000/solver:sha-abc1234"
runtime      = "docker"
network_mode = "solver-net"          # a network you created beforehand

# component "api", on the same network, reaches it as solver-service:50051
```

Declare `network_aliases` only when the DNS name has to differ from the
component name:

```toml
network_aliases = ["solver", "solver.internal"]
```

Two limits, both enforced rather than papered over:

- **The network must be user-defined.** `bridge`, `host` and `none` have no
  embedded resolver, and the CLI rejects an alias there. Keystone refuses the
  recipe instead of emitting a flag that fails at run time.
- **`runtime = "containerd"` cannot do this.** CNI knows `host`, `bridge` and
  `none`, and has no equivalent of a network alias. A recipe that asks
  containerd for either is refused — without the check it would fall through
  every branch and start the container on an empty network namespace, with no
  error at all. Under `runtime = "auto"`, a user-defined network or an alias
  selects the CLI runtime.

**Keystone does not create the network.** It is machine preparation, not
deployment: create it with your configuration management (`docker network
create solver-net`) and Keystone will use it. A plan naming a network that does
not exist is refused before the container is created, naming the network and
the command that would create it — rather than after the image has been pulled,
which is where the runtime would have reported it.

A note on `hostname`, because the distinction is easy to get backwards: inside
a user-defined network, Docker's embedded resolver answers to the container
name, the alias **and** the hostname. On the default `bridge` it answers to
none of them. So the line that matters is the network, not which field you set
— and the alias is still the right one to use, because a container has exactly
one hostname and any number of aliases, and the alias is the one Keystone keeps
stable for you.

## Lifecycle: health

```toml
[lifecycle.run.health]
check = "http://127.0.0.1:8080/healthz"   # http:// | https:// | tcp:// | cmd:…
interval = "10s"
timeout = "2s"
failure_threshold = 3
```

Declaring a health check changes two things: the component is only considered
*ready* when it first probes healthy, and it is only eligible for reuse on a
re-apply while it is healthy.

Without a health check, `last_health` stays `unknown` forever. That is expected.

### Probing a container with no shell

`check = "cmd:…"` is a shell command line: it runs through `/bin/sh -c`. An
image built `FROM scratch` has no `/bin/sh`, so that probe fails every time —
and a health probe that never passes takes the deployment down with it, because
a failed probe rolls the plan back while reporting that it did the right thing.

Use `exec` instead, which is an argv handed to the workload directly:

```toml
[lifecycle.run.health]
exec     = ["/rotaflux", "healthcheck"]
interval = "10s"
```

It is the equivalent of compose's `test = ["CMD", "/rotaflux", "healthcheck"]`.
`check` and `exec` are two ways of saying the same thing, so declaring both is
refused. `exec` works for process components too, where it means "run this argv
on the host, without a shell in between".

### Staying healthy after ready

Ready is the **first** healthy probe. A build that passes it and breaks a minute
later — a module that loads and then wedges the process, a leak, a dependency it
only reaches on its second request — would be kept: the apply already counted
as a success, and only the restart policy is left to act, restarting the bad
build over and over. `stable_for` makes the apply wait before it calls it a
success:

```toml
[lifecycle.run.health]
exec       = ["/opt/worker/worker", "plugins", "check"]
interval   = "5s"
failure_threshold = 4
stable_for = "2m"
```

For that long after the whole plan is up, every component **this apply started**
is watched. It fails the apply — which then rolls back like any other failed
apply — if it:

- dies, reaches `failed` or `stopped`, or is restarted by its restart policy;
- stays unhealthy for longer than its own check's patience, `interval ×
  failure_threshold` (20 s above). One failed probe is noise, and is tolerated;
- reaches the end of the window not healthy.

Without a health check only the first of those applies: staying up is all there
is to observe. Components reused unchanged by the apply are not watched; it did
not start them.

What it costs. The apply holds its lock through the window, so the answer to it —
over [MQTT]({{% relref "/control-planes/mqtt#what-an-apply-left-on-the-device" %}})
or HTTP — and any other apply wait for it. The window applies to every apply that
starts the component, a rollback and the plan resumed at boot included. Empty, the
default, means no window: the behaviour from before the field existed.

## Lifecycle: state version

```toml
[lifecycle.run.state]
version = 21
```

One number, answering one question: **is it safe to roll this component back?**

Keystone's rollback reverts binaries and images. It never touches what a
component wrote. So for a component that migrates its data on startup and
cannot go back, reverting the binary is not a recovery — it is a second
failure, on top of the first, in a shape that looks nothing like a deployment
problem.

Raise the number in the recipe of the build that introduces a migration; leave
it alone for a build that reads everything its predecessor wrote. Before rolling
back, the agent compares the two plans and refuses to cross a migration
backwards. The details, and what the comparison deliberately does not do, are
in [Plans and rollback](../plans/#what-rollback-does-not-undo).

## Lifecycle: shutdown

```toml
[lifecycle.shutdown]
script = "./api --drain"
```

Best-effort hook run when the component is stopped. Failures are logged, not
fatal. It has 10 seconds; then it is killed together with anything it started.
Before v0.27.0 only the shell was killed: a child it had started kept running,
and the stop waited for it.

## Security

Process components only. The equivalent of a systemd unit's `User=`,
`NoNewPrivileges=` and `AmbientCapabilities=`:

```toml
[lifecycle.run.security]
user = "svc:svc"
no_new_privileges = true
capabilities = ["CAP_NET_BIND_SERVICE"]
```

Anything declared here is enforced or the component refuses to start. Full
semantics in [Process privileges](../../security/process-privileges/).

## Resources

```toml
[resources]
open_files = 4096      # RLIMIT_NOFILE on the component, enforced
```

`open_files` is set on the component's own process, never on the agent.

`memory_limit` and `cpu_quota` under `[resources]` are **refused**: a recipe that
declares either fails to apply, naming them. They used to be accepted and applied
to nothing, for every component type, so a recipe could declare a 256 MB limit
and run unbounded.

For a **container**, limits go in `[lifecycle.run.container.resources]`, and
every field there is applied under both containerd and the CLI runtimes:
`memory_mb`, `memory_swap` (MB, memory plus swap, `-1` unlimited; needs
`memory_mb`), `cpu_shares`, `cpu_quota` and `cpu_period` (µs; the period
defaults to 100000 and needs a quota), `pids_limit`.

For a **process**, there are no memory or CPU limits: run it as a container, or
place it in a systemd slice.

## Dependencies

```toml
[[dependencies]]
name = "com.acme.database"   # another recipe's metadata.name
version = ">=2.0.0"          # optional semver constraint
type = "hard"                # hard (default) | soft | ordering
```

| Type | Must be in the plan? | Restarted when the dependency restarts? |
|---|---|---|
| `hard` | yes | yes |
| `soft` | no | yes, if present |
| `ordering` | yes | no |

`ordering` is the one people forget: use it when B must *start* after A but does
not care if A is later restarted. See [Dependencies](../dependencies/).

## Signing

A recipe loaded from a file must carry a detached signature
(`<recipe>.toml.sig`) verifiable against the trust bundle, checked **before any
hook runs**. Recipes pushed through the authenticated API are trusted by that
authentication instead. See [Signing](../../security/signing/).
