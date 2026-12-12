+++
title = "Metrics and alerting"
weight = 61
description = "What Keystone exports, and the alerts actually worth having."
+++

Prometheus metrics on `GET /metrics`, no authentication required beyond whatever
protects the rest of the HTTP adapter.

## Exported metrics

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `keystone_component_state` | gauge | `name`, `state` | `1` for the component's current state, `0` for the others |
| `keystone_component_state_health` | gauge | `name`, `state`, `health` | `1` for the current state+health combination |
| `keystone_component_restarts_total` | counter | `name` | Restarts since the agent started |
| `keystone_component_healthy` | gauge | `name` | `1` healthy, `0` unhealthy |
| `keystone_component_retained` | gauge | `name`, `version` | Always `1`: an earlier version kept on the device (`--keep-versions`), so going back to it needs no network |
| `keystone_component_info` | gauge | `name`, `version` | Always `1`: the version the plan in force runs. Replaced on every apply, so a component has one series |
| `keystone_component_cpu_percent` | gauge | `name` | CPU percent, process components only |
| `keystone_component_memory_rss_bytes` | gauge | `name` | Resident memory, process components only |
| `keystone_reconcile_total` | counter | `result` | Reconcile passes, by outcome: `ok`, `skipped`, `failed` |
| `keystone_reconcile_duration_seconds` | histogram | — | How long a pass takes |
| `keystone_reconcile_repairs_total` | counter | `component` | Components brought back to running by a pass |
| `keystone_reconcile_last_timestamp_seconds` | gauge | — | When the last pass ran, whatever its outcome |
| `keystone_dataset_age_seconds` | gauge | `name` | How old the active dataset is. Absent when the clock cannot be trusted |
| `keystone_dataset_stale` | gauge | `name` | `1` when the dataset is past its `max_age` |
| `keystone_dataset_refreshes_total` | counter | `name`, `result` | Refresh attempts: `updated`, `unchanged`, `failed` |
| `keystone_dataset_activations_total` | counter | `name`, `result` | Version switches: `ok`, `rolled-back`, `failed` |
| `keystone_container_host_access_total` | counter | `outcome` | Container components reaching into the host at an apply: `allowed` (`--container-policy=permissive`) or `refused` (`strict`) |
| `keystone_dataset_deltas_total` | counter | `name`, `result` | New versions that declared a delta: `applied` (built from the patch) or `fallback` (downloaded whole) |
| `keystone_clock_trusted` | gauge | — | `1` when the system clock is at least as late as the agent's evidence, `0` when it is behind it |
| `keystone_mqtt_connected` | gauge | — | `1` while the MQTT control plane is connected |
| `keystone_mqtt_identity_rejected` | gauge | — | `1` when the broker refused this device's credential at the last attempt (CONNACK 4 or 5, or a TLS alert about its client certificate) |

Plus the Go runtime and process collectors Prometheus adds by default.

## Alerts worth having

**A component is not running.** The one that matters most, and it is trustworthy
because of the [state guarantees](../../concepts/component-state/):

```yaml
- alert: KeystoneComponentDown
  expr: keystone_component_state{state="running"} == 0
        unless on(name) keystone_component_state{state="running"} == 1
  for: 2m
  annotations:
    summary: "{{ $labels.name }} is not running"
```

**Crash looping.** A component that restarts repeatedly is up but not well:

```yaml
- alert: KeystoneComponentFlapping
  expr: increase(keystone_component_restarts_total[15m]) > 5
  for: 5m
```

**Repaired repeatedly.** Periodic reconcile restarting the same component night
after night is a component with a problem nobody has looked at. The repair is
working; that is exactly why the underlying fault stays invisible:

```yaml
- alert: KeystoneComponentRepeatedlyRepaired
  expr: increase(keystone_reconcile_repairs_total[24h]) > 2
  annotations:
    summary: "{{ $labels.component }} keeps being repaired by reconcile"
```

**Stale dataset.** The one that matters most for a product whose answers depend
on its data: a scanner working from a six-week-old vulnerability feed still
answers, still reports healthy, and is wrong.

```yaml
- alert: KeystoneDatasetStale
  expr: keystone_dataset_stale == 1
  for: 1h
  annotations:
    summary: "{{ $labels.name }} is past its max_age on {{ $labels.instance }}"
```

**Dataset rolled back.** A published feed that a device could not live with.
Rare, and each one is worth looking at:

```yaml
- alert: KeystoneDatasetRolledBack
  expr: increase(keystone_dataset_activations_total{result="rolled-back"}[24h]) > 0
```

**Untrusted clock.** The device is checking certificate expiry against an
approximate time, so a revoked or expired signer may still be accepted. Nothing
else about the device looks wrong, which is exactly why this needs an alert:

```yaml
- alert: KeystoneClockUntrusted
  expr: keystone_clock_trusted == 0
  for: 30m
  annotations:
    summary: "clock behind known-good time; certificate expiry is not being enforced as configured"
```

**Refused identity.** The broker refuses the device's credential, usually a
revoked token. The device keeps running what it has, and nothing can reach it
until someone replaces the credential:

```yaml
- alert: KeystoneIdentityRejected
  expr: keystone_mqtt_identity_rejected == 1
  annotations:
    summary: "the MQTT broker refuses this device's credential; no control plane can reach it"
```

**Unhealthy but running.** The process is alive and failing its own probe — often
the earliest signal of a dependency problem:

```yaml
- alert: KeystoneComponentUnhealthy
  expr: keystone_component_healthy == 0
  for: 5m
```

**Memory creep.** Cheap to add, and it catches the leak before the OOM killer
does:

```yaml
- alert: KeystoneComponentMemoryGrowth
  expr: keystone_component_memory_rss_bytes > 500e6
  for: 30m
```

## Scraping edge devices

Prometheus pulling from a fleet behind NAT usually does not work. Two options that
do:

- **Push**: a Prometheus agent or Grafana Alloy on the device with remote-write.
- **Events**: enable the MQTT adapter and consume `events/state` /
  `events/health` centrally. You lose PromQL over raw samples but gain a view that
  works through NAT.

## Do not alert on the agent alone

`/healthz` tells you the *agent* is alive. An agent can be perfectly healthy while
supervising nothing at all — for instance after an operator called `/v1/plan/stop`,
which the agent deliberately remembers across reboots. Alert on component state,
and on plan status, not just on agent liveness. `/readyz` folds both into one
status code for a probe (see the [API reference](../../reference/api/#get-readyz)).

Which version runs where, across a fleet:

```promql
count by (name, version) (keystone_component_info)
```
