+++
title = "MQTT"
weight = 53
description = "Topics, QoS, and last-will for presence."
+++

The classic IoT transport, and usually the one already deployed. Works with any
MQTT 3.1.1 broker — Mosquitto, EMQX, HiveMQ, AWS IoT Core, Azure IoT Hub.

```bash
keystone --mqtt-broker tls://broker.acme.com:8883 --mqtt-device-id edge-001
```

## Topics

```mermaid
flowchart LR
    ROOT["keystone/{tenant}/{deviceId}"] --> CMD["cmd/*"]
    ROOT --> RESP["resp/*"]
    ROOT --> EV["events/state, events/health"]
    ROOT --> ST["status: online / offline"]
```


Everything under `keystone/{tenant}/{deviceId}/`:

| Direction | Topic | Purpose |
|---|---|---|
| agent subscribes | `keystone/{tenant}/{deviceId}/cmd/+` | `apply`, `stop`, `status`, `components`, `graph`, `restart`, `stop-comp`, `health`, `recipes`, `add-recipe`, `self-update` |
| agent publishes | `keystone/{tenant}/{deviceId}/resp/+` | One response topic per command |
| agent publishes | `keystone/{tenant}/{deviceId}/events/state` | Component state updates |
| agent publishes | `keystone/{tenant}/{deviceId}/events/health` | Health updates |
| agent publishes | `keystone/{tenant}/{deviceId}/status` | Last will: `online` / `offline` |

The command/response split (rather than MQTT 5 request/response) keeps it
compatible with 3.1.1 brokers, which is what most industrial gear speaks.

### Tenant and device ID

Every topic is under a tenant: `--mqtt-tenant acme` (`KEYSTONE_MQTT_TENANT`), or
the tenant of an [enrolment](../../security/enrolment/). **The agent refuses to
start with MQTT and no tenant.** There is no tenant-less form and no default
tenant: a default would publish a misconfigured device under the wrong tenant
without a word, and under MQTT 3.1.1 a publish the broker's ACL denies is dropped
silently.

The names follow the control plane's rules exactly, so a name one side accepts
the other does not refuse:

| Name | Rule |
|---|---|
| Tenant | A DNS label: lowercase letters, digits and inner hyphens, at most 63 characters |
| Device ID | 1 to 128 of `A-Z a-z 0-9 . _ -`; `.`, `..`, `cmd` and `resp` are reserved |

The default client ID is `keystone-{tenant}-{deviceId}`, so the same device ID
under two tenants on one broker does not make the two clients evict each other.
`--mqtt-client-id` overrides it.

## What an apply left on the device

The response to `cmd/apply` carries `outcome`, which says what the device is
running now. Read it instead of the error text: "apply failed" and "apply
failed and was rolled back" leave a device in opposite states, and the text is
for people.

```json
{
  "correlationId": "rollout-42",
  "success": false,
  "error": "apply failed and rollback was completed: component worker stayed unhealthy for 20s, inside its stable_for of 2m0s",
  "outcome": "rolled_back"
}
```

| `outcome` | `success` | The device is running |
|---|---|---|
| `applied` | `true` | The new plan. Every component it started came up healthy and, where the recipe declares [`stable_for`]({{% relref "/concepts/recipes#staying-healthy-after-ready" %}}), stayed so |
| `rejected` | `false` | Whatever it ran before: the apply was refused before it touched anything (invalid plan or recipe, `planPath`, another apply in progress) |
| `failed` | `false` | What the failed apply left: there was nothing to roll back to (the first plan, or a re-apply of the plan in effect). Read the plan status |
| `rolled_back` | `false` | The previous plan again |
| `rollback_failed` | `false` | Not a known plan: the apply failed and so did re-applying the previous one. Needs attention |
| `rollback_refused` | `false` | What the failed apply left: rolling back would have crossed a declared [state migration]({{% relref "/concepts/recipes#lifecycle-state-version" %}}) |

A dry run answers without `outcome`: it changes nothing, so there is nothing to
report beyond `success` and `error`. Its `data` is the reconcile it would run,
`{"stopOrder": [...], "startOrder": [...], "noTouch": [...]}`, not the plan
status: the plan in force is the one it did not touch.

The same outcome is kept as `lastApply` on the plan status (`cmd/status`,
`GET /v1/plan/status`), with the time it finished and the error. That is the way
to learn what happened when the response itself was lost, for instance because
the controller was disconnected while the apply ran. It lives in memory, so an
agent restart clears it.

**The response comes when the apply is over**, rollback and observation window
included. A recipe with `stable_for = "2m"` delays the answer by at least those
two minutes; a controller's timeout has to allow for it.

### Refusals that are not results

Two other answers arrive on `resp/apply` with the same `correlationId` and
`success: false`, and neither is the result of the apply:

```json
{
  "correlationId": "rollout-42",
  "success": false,
  "error": "command \"rollout-42-a\" was already executed; ignoring a duplicate delivery",
  "commandId": "rollout-42-a",
  "duplicate": true
}
```

- `"duplicate": true`: the `commandId` was already executed. Commands are
  handled concurrently, so a retry sent while the first delivery is still
  running is refused **before** the first one answers.
- `"retained": true`: the command was published with retain and was not
  executed.

Neither carries `outcome`. That is the rule for a controller: **on `resp/apply`,
only a response with `outcome` says what an apply did.** Responses to `apply` and
`self-update` echo the `commandId` they were sent with, so a controller that
sends a fresh one per attempt can tell its attempts apart.

The memory of executed `commandId`s lasts `--mqtt-command-dedupe-ttl` (10
minutes by default) and does not survive an agent restart.

## Replacing the agent itself

`cmd/self-update` asks the device to replace the agent. The agent downloads the
binary, checks its digest and signature, and **proposes** it: it leaves the
binary, signature and certificate in `staging/` and exits so systemd starts it
again. It does not install anything. Under the A/B unit `/opt/keystone` is
read-only to the agent, and the pre-start gate, running as root, verifies the
proposal **again** with the version already installed, installs it into
`versions/` and moves `current`. A compromised agent can propose a binary, but
cannot get one run that the trust bundle does not vouch for.

```json
{
  "commandId": "upd-2026-09-24-01",
  "version": "v0.12.0",
  "uri": "https://artifacts.example.net/keystone-v0.12.0-arm64",
  "sha256": "…",
  "restart": true
}
```

`sha256` is required. Nothing is stopped while the binary downloads — the new
version is installed into its own directory and only the final restart
interrupts anything — and the response is published **before** the agent exits,
so the command that ordered the update is not the one whose answer disappears.

`restart: false` installs without restarting, leaving the timing to an operator
who knows when the device can afford it. The update does not take effect until
something restarts the agent.

If the new version fails to start, or starts and cannot prove itself, the
pre-start gate rolls it back without anyone asking. Proving itself means two
things: the plan converged, **and** a control plane has heard from the device —
see [self-update]({{% relref "/concepts/plans" %}}) for why starting is not
enough on its own. Rolling back to a version from before staged artifacts were
linked costs that version a download of every one of them, so their URIs have
to be reachable: see
[Going back to an older agent](../../internals/artifacts/#going-back-to-an-older-agent).

**Proving itself has a deadline.** The gate counts *starts*, and nothing else
restarts a version that starts fine and then cannot confirm — it converges and
never reaches the control plane, or reaches it and never converges. Such a
version would run unconfirmed forever. So a version on trial that has not
confirmed within `--self-update-confirm-timeout` (default 5 minutes) says so in
its log and exits for a restart, leaving its components running for the next
start to adopt. The gate counts that start, and rolls back after its limit
(three by default): about 15 minutes, with no component restarted along the
way. `0` disables the deadline, and with it the rollback of a mute version.

**`version` names the install directory**, and that name is the version's
identity from then on: the pending marker, the rollback target and the version
the device confirms. It does not have to match what the binary reports about
itself; release binaries report `0.12.4` and are usually named `v0.12.4`, and
both work.

**A version that failed can be retried.** It stays installed after the gate
rolls it back. Sending the same command again once the cause is fixed reuses
it — provided the binary is byte-for-byte the same. Different bytes under a name
already installed are refused: a version name must mean one binary everywhere.
The running version and the confirmed one are always refused.

**Requires `--self-update-root`.** An agent without it refuses the command
rather than half-answering, which is what every install upgraded from outside
should do.

## A broker that is away does not stop the agent

The agent starts whether or not the broker answers, and keeps retrying the
first connection in the background; subscriptions and the online status are set
up whenever it succeeds. It used to exit when the first
connection failed, which on a device after a power cut — the router back after
the device — meant restarting in a loop supervising nothing until systemd gave
up on the unit. A control plane being away is the normal case at the edge, and
must never stop the agent running what it already knows.

### Reconnecting without a stampede

When a broker restarts, every device connected to it loses its connection in
the same second. Up to v0.15 they all came back in the same second too, and
stayed in step on every retry after, because the waits had no randomness in
them. The broker met its whole fleet's TLS handshakes and subscriptions at
once, at every retry. Now the agent keeps its own connection loop:

| What happened | Next attempt |
|---|---|
| A connection that had lasted a minute or more was lost | After a random wait between 0 and 10 s, so the fleet comes back as a ramp |
| An attempt failed (no route, timeout, TLS, broker unavailable) | After a backoff from 2 s doubling up to `--mqtt-max-reconnect-wait` (60 s), each wait drawn from its upper half |
| A connection was lost within a minute of being made | Counted as a failed attempt. Two clients sharing a client ID evict each other; reconnecting at once kept them doing it as fast as the broker allowed |
| The broker refused the identity (CONNACK 4 or 5) | Every 7.5 to 15 min, see below |

The cap is what decides how long a device stays away after a long outage: by
then every wait is at the cap, and the device notices the broker is back only
at its next attempt. An attempt into a silent cut (the TCP connection opens,
nothing answers) also costs the 30 s connect timeout. Measured on 20
devices with silent cuts, a 5 min cap (the default before v0.25.0) kept them away up
to 1 min 50 s after a 5 min outage and 4 min 44 s after a 30 min one. With
60 s, the worst case after any outage is about 90 s. A larger fleet on a small
broker can raise it: with the waits drawn from their upper half, devices come
back spread over the second half of the cap.

### A refused identity

A broker that answers CONNACK 4 (bad user name or password) or 5 (not
authorised), or that ends the TLS handshake over the device's client
certificate, is not away: it has refused this device's credential, as when its
token was revoked or its certificate expired. Retrying at the usual pace cannot change that and only
loads the broker. The agent:

- logs it once as an `ERROR`, then a short line per attempt:
  `[mqtt] ERROR the broker refused this device's identity …`;
- sets `keystone_mqtt_identity_rejected` to `1` (see
  [Metrics]({{% relref "/operations/metrics" %}})), worth an alert: the device
  keeps running what it has, but no control plane can reach it;
- retries every 7.5 to 15 min. A credential replaced or reinstated meanwhile is
  used at the next attempt, since the token file and TLS files are read again at
  each one; a restart of the agent tries at once.

A certificate counts as refused when the broker sends a TLS alert about it:
`bad_certificate`, `unsupported_certificate`, `certificate_revoked`,
`certificate_expired`, `certificate_unknown`, `unknown_ca`, `access_denied` or
`certificate_required`, under TLS 1.2 and 1.3 alike. The agent always offers its
configured certificate, even when the broker names other CAs as acceptable, so
the broker judges it and says so instead of answering a bare
`handshake_failure`. An alert about anything else, and the agent refusing the
**broker's** certificate (`--mqtt-tls-ca` does not match), are ordinary failed
attempts. Before v0.21.0 a refusal in the handshake was not recognised at all.

## A slow command does not silence the channel

Each command handler runs in its own goroutine (`SetOrderMatters(false)`).
That is not a performance tweak — it is what keeps the device reachable.

An apply downloads artifacts, which can take minutes on a bad link. Paho's
default routes every message through one goroutine and its documentation is
explicit that handlers must not block; with that default, a long download makes
the agent stop answering **every** other command, stops the PINGRESP being
processed, and after `KeepAlive` the client decides the connection is dead and
reconnects. Measured on a 3m13s download: status queries unanswered, then
`response publish timeout`, then a reconnect — while HTTP on loopback answered
normally the whole time. The agent was never down; the only channel that could
reach it was.

Where MQTT is the only way in, that is the difference between watching an
update and waiting blind for it.

Concurrent commands are still safe: the agent refuses a second apply while one
is running rather than interleaving them, and the read-only commands answer
throughout. The refusal names what is running — a requested apply, the resume of
the saved plan after a boot, or a periodic reconcile — and is retryable.

## Knowing what build is out there

The periodic state event carries `agentVersion`, and the health response carries
`agent_version` and `agent_commit`:

```json
{
  "timestamp": "2026-09-22T10:00:00Z",
  "deviceId": "gw-01",
  "agentVersion": "0.10.0",
  "planStatus": "running",
  "components": [ ... ]
}
```

It is reported rather than waited for on purpose. On a device that can only
reach outwards — behind NAT, no VPN, no jump host — this is the only way to
answer *what is running here*, and that answer is what tells you which devices
to upgrade, whether an upgrade landed at all, and which one has been sitting on
a withdrawn build for months. Asking each device would require being able to
reach it, which is exactly what this deployment shape does not allow.

## Plan status in a response and in the state event

The plan's state comes in two messages, under two different keys:

| Message | Where the plan's state is | Shape |
|---|---|---|
| `resp/status`, the answer to `cmd/status` | `data.status` | The plan status, the same document `GET /v1/plan/status` returns: `status`, `planPath`, `lastApply`, `components`, … |
| `events/state`, published periodically | `planStatus` | The state event: `planStatus`, `planPath`, `agentVersion`, `updateStatus`, `components` |

```json
{
  "correlationId": "c-42",
  "success": true,
  "data": {
    "status": "running",
    "planPath": "runtime/plans/applied.toml",
    "lastApply": { "at": "2026-12-07T15:45:55Z", "outcome": "applied" },
    "components": [ ... ]
  }
}
```

They are two documents, not one under two names: the response carries what a
controller asked for, `lastApply` included, and the event carries what the
device volunteers, its build and update state included. A consumer that reads
the plan's state from both has to read both keys; reading `planStatus` from the
response finds nothing.

## Presence via last will

The agent connects with a last-will message on `keystone/{tenant}/{deviceId}/status`. If it
drops off the network, the **broker** publishes `offline` on its behalf. Your fleet
view gets device presence for free, without polling — and, crucially, it works when
the device is unable to tell you anything itself.

## QoS

`--mqtt-qos` (default 1) applies to commands and responses:

| QoS | Guarantee | Use when |
|---|---|---|
| 0 | At most once | High-frequency telemetry you can afford to lose |
| 1 *(default)* | At least once | Commands. Handlers must tolerate a duplicate |
| 2 | Exactly once | You need it and the broker supports it well |

QoS 1 means a command can be delivered twice. That is fine here: applying the same
plan twice is a no-op thanks to [reconcile](../../concepts/reconcile-and-reuse/) —
the design of the apply path is what makes at-least-once delivery safe.

## TLS and credentials

```bash
keystone --mqtt-broker tls://broker:8883 --mqtt-device-id edge-001 \
         --mqtt-tls-ca /etc/keystone/ca.pem \
         --mqtt-tls-cert /etc/keystone/device.pem \
         --mqtt-tls-key /etc/keystone/device.key
```

Username/password (`--mqtt-user`, `--mqtt-pass`) works too. Every MQTT flag has a
`KEYSTONE_MQTT_*` environment equivalent, which is usually how you configure it
under systemd — see [Environment variables](../../reference/env/).

**A per-device identity** can come from [enrolment](../../security/enrolment/)
instead of files you place by hand: with `--enrol-dir` the agent takes its client
certificate, key, broker CA, tenant and device ID from what `keystone enrol` wrote,
renews the certificate itself, and reconnects with the new one without a restart.
An identity enrolled by [token claim](../../security/enrolment/#enrolment-by-token-claim)
connects instead with the device ID as user name and the token as password, read
from its file at every connection attempt.

**A component on the same broker** gets the device's identity with
`device_identity = true` in its recipe, as a second connection under the same
credentials with its own client ID. No component inherits the agent's
`KEYSTONE_MQTT_PASS` or `KEYSTONE_MQTT_TLS_KEY`.

**The transport CA must not be a code CA.** The agent refuses to start if any
certificate in `--mqtt-tls-ca` or in the `--mqtt-tls-cert` chain shares a key with a certificate in `KEYSTONE_TRUST_BUNDLE`. The
error names the certificate and both files. A CA that issues broker or device
certificates, if also trusted for code, would let anyone who can obtain a
connection certificate get a recipe accepted. See
[Signing](../../security/signing/).

### A self-signed broker does not need verification turned off

Point `--mqtt-tls-ca` at the broker's own certificate:

```bash
keystone --mqtt-broker tls://broker.internal:8883 --mqtt-tenant acme --mqtt-tls-ca /etc/keystone/broker-cert.pem
```

That keeps the encryption **and** the identity check. The certificate being
self-signed is not the problem; not knowing which certificate to expect is.

`--mqtt-tls-verify=false` also exists, for a lab where the certificate changes
under you. It accepts **any** certificate, so anyone able to intercept the
connection can impersonate the broker — on the channel that carries plans. The
agent logs a warning for the whole run when it is set. TLS 1.2 is the floor
either way.

## Broker ACLs are part of your security

Restrict each device's credentials to its own `keystone/{tenant}/{deviceId}/#` subtree.
Otherwise one compromised device can publish commands to every other device on the
broker.

A mistake in the ACL shows as silence, not as an error. Under MQTT 3.1.1 a publish
the broker denies is dropped, and Mosquitto with an `acl_file` grants every
subscription and filters at delivery, so a device without read access to its
`cmd/` topics connects, subscribes, logs nothing wrong, and never receives a
command. Check a new ACL by sending a command and watching for its response.
