+++
title = "Component state"
weight = 24
description = "What each state means, and the liveness guarantees you can rely on."
+++

`GET /v1/components` is meant to be trustworthy enough to alert on. This page is
the contract.

{{% notice style="primary" title="Like you're five" %}}
If the toy is broken, the note that comes back says *broken*. It never says
*"playing happily"* about a toy that is lying on the floor in pieces. Even when
that is more embarrassing.
{{% /notice %}}

## The states

| State | Meaning |
|---|---|
| `none` | Known from the plan; nothing installed or started yet |
| `stopped` | Not running: never started, stopped on request, or exited cleanly with no applicable restart policy |
| `running` | A managed instance is alive **and supervised** |
| `failed` | Terminal: crashed with no applicable restart policy, or exhausted `max_retries` |

The supervisor also has transient states — `installing`, `starting`, `stopping` —
which appear in the log as `[supervisor] component=… state=…`. They are *not*
published for plan components: as far as the API is concerned a component goes from
`none` to `running` (or `failed`). Only the `--demo` stack publishes raw supervisor
states.

`last_health` is `healthy`, `unhealthy` or `unknown`. Only components that declare
`[lifecycle.run.health]` ever get a verdict; the rest stay `unknown` forever, which
is not a problem.

`retained` lists the earlier versions kept on the device besides `version`, newest
first, each with the sha256 of its artifacts (`--keep-versions` or the recipe's
`keep_versions`, see
[Keeping earlier versions](../../internals/artifacts/#keeping-earlier-versions)).
It is absent when nothing is kept.

```mermaid
flowchart TB
    N["none"] --> R["running"]
    R --> S["stopped"]
    R --> F["failed"]
    S --> R
    F --> R
```

`none` on a fresh apply, `running` once it is up and supervised, `stopped` on a clean
exit or an explicit stop, `failed` when it crashed with no applicable restart policy
or exhausted its retries. A restart or a new apply takes it back to `running`.


## The guarantees

These hold at every write path — the runner's exit callback, an explicit stop, and
the periodic state poller:

- A component reported `running` **has a live supervision loop**: its health probe
  and restart policy are active.
- A component reported `running` with `pid > 0` **has that PID alive**. Keystone
  never advertises a PID that no longer exists; when a process is gone the PID is
  cleared to `0` and the state moves to `stopped` or `failed`.
- **Every exit updates the state, including a clean one.** A process that traps
  `SIGTERM` and shuts down gracefully under `restart_policy = "on-failure"` is
  reported `stopped`, not left at its last good state.
- `last_health` is reset to `unknown` when a component exits. Something that is
  gone cannot still be healthy.
- A failed apply unwinds through the same teardown as an explicit stop, so a
  component the agent gave up on does not linger as `running`.

### Containers

A container component reports `pid = 0`: there is no host PID that means
anything. The same guarantees hold for it, because the agent asks the container
runtime instead (containerd for the task status, or `docker`/`podman`/`nerdctl
inspect`):

- The state poller asks at most every two seconds per container, so a container
  killed out of band reads `stopped` within that, even if the loop watching it
  missed the exit.
- A reconcile asks before reusing one, and restarts a container the runtime says
  is not running.
- **A runtime that cannot answer is not a verdict.** A containerd or CLI error
  leaves the state as it was and is logged: reading it as "dead" would restart
  healthy containers whenever the daemon hiccups.
- Losing the watch is not an exit either. When the runtime's wait fails (the
  CLI's `wait` killed, the daemon or containerd restarting), the agent asks
  whether the container still runs and, if it does, watches it again instead of
  replacing it. Only a definite "not running" ends it.

## Why this is spelled out

These guarantees exist because they were once absent. In production, an InfluxDB
component was killed during a re-apply; the agent kept advertising it as
`running` / `healthy` with a PID that no longer existed, and a downstream data
pipeline was silently broken for minutes — the alerting looked green the whole
time.

The cause was two-fold: the reconcile logic decided a component could be reused by
reading cached state alone, and the runner's exit callback only updated the store
when the exit was an *error*. A clean exit therefore froze the record at
`running/healthy` forever, which then made the corpse look like a valid candidate
for reuse.

Reading it as a sequence makes the trap obvious:

```mermaid
sequenceDiagram
    participant RU as Runner
    participant AG as Agent
    participant ST as Store

    RU->>RU: exits, code 0
    RU->>AG: onExit(nil)
    Note over AG: only errors were recorded
    AG--xST: nothing written
    Note over ST: still says running,<br/>healthy, pid 180072
    Note over ST: a later apply sees that<br/>and adopts a dead component
```


Both are fixed
([#10](https://github.com/carlosprados/keystone/issues/10)), and the rules above
are what the fix guarantees. The lesson generalises: **cached state is not
liveness**. Ask the kernel.

## Watching it

```bash
watch -n1 'curl -s localhost:8080/v1/components | jq -r ".[] | \"\(.name) \(.state) pid=\(.pid) \(.last_health)\""'
```

Prometheus metrics carry the same information for alerting — see
[Metrics](../../operations/metrics/).

## Recovery after an agent crash

If the agent itself is killed (SIGKILL, OOM, segfault), its children are
reparented to init and survive with no supervisor. On the next boot the agent
re-applies the last plan. A survivor of a component whose recipe and
dependencies are unchanged is **adopted**: the same PID, supervised again,
without a restart. Any other survivor is reaped once the apply has had its
chance to claim it. Persisted `running` states are informational after a crash,
never authoritative.

Survivors are recognised by being reparented to PID 1, and, since v0.21.0, by
being the very process the previous run recorded. The snapshot pins each PID to
the kernel's boot ID and the process's start time; a PID that the host has
rebooted under, or that died and was handed to another process, is left alone
and logged (`pid … is no longer the process the previous run started`), never
adopted or signalled. Most system services are children of init too, so the PID
alone was not enough. A snapshot written by an older agent has no identities,
and its survivors are judged by the old rule once.

Under a subreaper (`systemd --user`, `tini`, `dumb-init`) survivors are not
reparented to PID 1, and are then neither adopted nor reaped.

**Containers.** With `runtime = "containerd"` a running container the agent
labelled is adopted the same way, logged as `container adopted, not restarted`
(before v0.27.0 the agent logged `container started` for it too). Its stdout and
stderr reach the agent through containerd FIFOs, which only the agent reads.
While the agent is away, a container that writes more than the pipe holds (about
64 KB) blocks on its next write until the agent is back and attaches again.
Before v0.27.0 the adopted container was not reattached, so it stayed frozen for
good while the agent reported it `running`. The CLI runtimes (`docker`,
`nerdctl`, `podman`) adopt nothing: a container left from the previous run is
removed and a new one started.
