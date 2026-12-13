# Component State and Reuse

`GET /v1/components` is meant to be trustworthy enough to alert on. This
document states what each component state means, what the agent guarantees
about it, and when a re-apply keeps a component running instead of restarting
it.

## States

These are the states `GET /v1/components` reports:

| State | Meaning |
|-------|---------|
| `none` | Known from the plan, nothing installed or started yet |
| `stopped` | Not running. Either never started, stopped on request, or exited on its own with code 0 and no restart policy that applies |
| `running` | A managed instance is alive and supervised |
| `failed` | Terminal failure: crashed with no applicable restart policy, or exhausted `max_retries` |

The supervisor also has transient lifecycle states — `installing`, `starting`,
`stopping` — which show up in the agent log as
`[supervisor] component=<name> state=<state>`. They are not published to the API
for plan components: an apply moves a component from `none` straight to
`running` (or `failed`) as far as `/v1/components` is concerned. The one
exception is the `--demo` stack, which publishes raw supervisor states.

`last_health` is `healthy` / `unhealthy` / `unknown`. Only components that
declare `[lifecycle.run.health]` ever get a verdict; the rest stay `unknown`
forever, and that is not a problem.

## Liveness guarantees

- A component reported `running` has a live supervision loop attached: its
  health probe and restart policy are active.
- A component reported `running` with `pid > 0` has that PID alive. The agent
  never advertises a PID that no longer exists — when a process is gone, the
  PID is cleared to `0` and the state moves to `stopped` or `failed`.
- Every exit the runner will not retry updates the state, including a clean
  exit with code 0. A process that traps `SIGTERM` and shuts down gracefully
  under `restart_policy = "on-failure"` is reported `stopped`, not left at its
  last known good state.
- `last_health` is reset to `unknown` when a component exits: a component that
  is gone cannot still be healthy.
- A failed apply unwinds through the same teardown as an explicit stop, so a
  component the agent gave up on does not linger as `running`.

Container components report `pid = 0` (there is no host PID to probe). For
those the agent asks the container runtime (containerd task status, or the
CLI's `inspect`): the poller at most every two seconds per container, a
reconcile before reusing one. Only a definite "not running" counts; a runtime
error keeps the last known state. A failed exit watch is checked the same way
before it is read as an exit.

## Reuse on re-apply

Applying a plan is a reconcile, not a restart: components whose recipe identity
and digest are unchanged are candidates to be kept running as-is (they show up
as `no_touch` in the reconcile log). Keeping one is only safe when there is
something watching it, because a reused component gets no new supervision loop
— whatever restart policy and health probe it has must already be attached.

So a component is reused only when all of these hold:

1. it is reported `running`;
2. it has a live supervision loop;
3. its process is alive (when it runs as a process); and
4. it is reported `healthy`, if it declares a health check.

Otherwise the agent tears down what is left of the previous instance and starts
a fresh one. The decision is taken twice — when the reconcile is planned and
again when the component's layer starts, as the first step of its lifecycle —
because a component can die in between; the log records the outcome:

```
[agent] component=api msg=reusing existing running instance (no restart)
[supervisor] component=api state=running adopted=true msg=kept the instance already running
[agent] component=api msg=reuse revoked, starting a fresh instance
```

Adoption is an explicit supervisor transition (`Component.AdoptFn`): an adopted
component runs no install or start hook, and unwinding a failed layer leaves it
running.

Reuse is never assumed from cached state alone. Cached state records the last
observed transition, and a component can read `running/healthy` while its
process is already gone; adopting one of those would freeze the API on a lie
and leave the component unsupervised (see issue #10).

## Recovery after an agent crash

If the agent itself is killed (SIGKILL, OOM, segfault), its children are
reparented to init and survive with no supervisor. On the next boot the agent
resets the persisted component states and re-applies the last plan. A survivor
of a component whose recipe and dependencies are unchanged is **adopted** — the
same PID, supervised again, without a restart. Any other survivor is reaped once
the apply has had its chance to claim it. Persisted `running` states are
informational after a crash, never authoritative.

Survivors are recognised by being reparented to PID 1, and, since v0.21.0, by
being the very process the previous run recorded. The snapshot pins each PID to
the kernel's boot ID and the process's start time; a PID that the host has
rebooted under, or that died and was handed to another process, is left alone
and logged (`pid … is no longer the process the previous run started`), never
adopted or signalled. Most system services are children of init too, so the PID
alone was not enough. A snapshot written by an older agent has no identities,
and its survivors are judged by the old rule once. Under a subreaper
(`systemd --user`, `tini`, `dumb-init`) they are not, and are then neither
adopted nor reaped.

Containers under `runtime = "containerd"` are adopted too, and logged as
`container adopted, not restarted`. Their output reaches the agent through
containerd FIFOs: while the agent is away, one that writes more than the pipe
holds (about 64 KB) blocks until the agent is back and attaches again (before
v0.27.0 it was never reattached and stayed frozen). The CLI runtimes adopt
nothing: the old container is removed and a new one started.
