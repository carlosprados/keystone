+++
title = "Device enrolment"
weight = 45
description = "Give each device its own MQTT identity, and keep it renewed."
+++

`keystone enrol` gives a device its own transport identity, in one of two kinds:

- **A certificate.** The device generates a key that never leaves it, gets a
  certificate for that key from an **enrolment server**, and receives the CA to
  trust the broker with. From then on the agent renews the certificate by itself.
  This is the stronger of the two, and sections 1 to 3 below describe it.
- **A token**, claimed from a **token claim server** with a fleet claim token. The
  device connects to the broker with its device ID as user name and the token as
  password. See [Enrolment by token claim](#enrolment-by-token-claim).

The bootstrap file's `version` decides which: `1` is a certificate, `2` a token
claim. Either way the agent runs with `--enrol-dir`, and a component can be given
the same identity with [`device_identity`](#sharing-the-identity-with-a-component).

This is about the connection to the broker. It has nothing to do with what code
the device runs: that is still decided by [signatures](../signing/) and the trust
bundle, and the two are kept apart on purpose.

## 1. The bootstrap file

An operator delivers a small JSON file to the device, out of band, readable only
by the user the agent runs as (`keystone` in the shipped units, mode `0600`):

```json
{
  "version": 1,
  "enrolUrl": "https://enrol.example:8443",
  "token": "kst1_<32 hex>_<43 base64url>",
  "tenant": "acme",
  "device": "pi-1",
  "caPin": "sha256:<64 hex>",
  "expiresAt": "2026-10-01T00:00:00Z"
}
```

- **`token`** is single-use and expires at `expiresAt`.
- **`caPin`** is the SHA-256 of the DER of the **CA** that the server's TLS chain
  ends at, never of the server's own certificate. The device trusts the server
  through that CA and nothing else: not the system roots, and not a public
  certificate for the same name.
- **`tenant`** and **`device`** become the certificate's name,
  `CN=<tenant>/<device>`, and the MQTT topic path `keystone/<tenant>/<device>/…`.
  They follow the [MQTT naming rules](../../control-planes/mqtt/#tenant-and-device-id):
  the tenant is a lowercase DNS label, the device ID 1 to 128 of `A-Z a-z 0-9 . _ -`.

A file with an unknown `version`, or any field the agent does not know, is refused.

## 2. Enrol

Run it as the user the agent runs as, so the agent can read the key and write
its renewals:

```bash
cd /var/lib/keystone
sudo -u keystone keystone enrol --bootstrap /var/lib/keystone/bootstrap.json --dir /var/lib/keystone/enrol
```

The `cd` lets it use the agent's clock mark in `runtime/state`.

What it does:

1. Checks the bootstrap, and that the token has not expired. Time comes from the
   agent's clock, so a device with no RTC is not fooled by a clock at 1970.
2. Generates a P-256 key and a certificate request for `CN=<tenant>/<device>`.
3. Sends `POST {enrolUrl}/enrol/v1` over TLS verified against the pinned CA.
4. Checks the answer before writing anything. The certificate must be for the key
   it just generated, under the name it asked for, and issued for clientAuth.
5. Writes the key (`0600`), the certificate chain and the broker CA.
6. Deletes the bootstrap file, since the token is spent.

A server that is rate limiting (`429`) is waited out, `Retry-After` plus jitter,
and asked again. A refused token (`403`: unknown, used or expired) writes nothing
and keeps the bootstrap file.

The directory already holding an identity is refused: it renews itself. To enrol a
device again (see [When renewal stops](#when-renewal-stops)), pass `--replace` with
a new bootstrap file.

`keystone enrol --help` lists the options.

## 3. Run the agent with it

```bash
KEYSTONE_ENROL_DIR=/var/lib/keystone/enrol
KEYSTONE_MQTT_BROKER=ssl://broker.example:8883
```

With `--enrol-dir` (`KEYSTONE_ENROL_DIR`) the agent takes from the enrolment:

- the MQTT client certificate and key, and the broker CA;
- the tenant (`--mqtt-tenant`) and the device ID (`--mqtt-device-id`).

Setting any of those explicitly to something else **refuses the start**. A device
ID that differs from the certificate's name would put the device under topics its
certificate does not cover, and a broker ACL drops those publishes without a word.

The broker URL is not part of the enrolment; set it as before.

## What is written

```text
/var/lib/keystone/enrol/
├── current -> gen-1790535000000000000
├── gen-1790535000000000000/
│   ├── device.key        0600
│   ├── device.crt        leaf + issuing CA
│   ├── broker-ca.pem
│   └── enrolment.json    server, pin, tenant, device, notAfter, renewAfter
└── gen-1790000000000000000/   the previous one, kept until the next renewal
```

Each enrolment or renewal writes a whole new generation and then switches
`current` in one rename. Key, certificate and broker CA therefore always change
together: nothing ever reads a new key with an old certificate, and an
interrupted write leaves a directory nobody points at.

The agent reads its files through `current`, so it sees a renewal as soon as the
link moves.

## Renewal

The agent renews at `renewAfter`, two thirds of the certificate's life, judged by
its [clock](../signing/#devices-whose-clock-cannot-be-trusted), which never goes backwards.

- It generates a **new** key, and sends `POST {enrolUrl}/enrol/v1/renew`
  authenticated by the current certificate over mTLS.
- Only after a `200` does the new key replace the old one. Until then, and after
  any failure, the device keeps using the old key and certificate: there are never
  two keys in play.
- On success it reconnects to the broker with the new certificate, without a
  restart. It does not wait for the next disconnect, because the server has
  already superseded the old certificate.
- Every connection attempt re-reads the certificate files, so an automatic
  reconnect uses them too.

| Answer | What the agent does |
|---|---|
| `200` | Switches to the new identity and reconnects |
| `429` | Waits `Retry-After` plus jitter, and asks again |
| Network error, `5xx` | Retries with backoff, 1 min doubling to 1 h |
| `400`, `401` | Logs it, keeps the right to renew, tries again in an hour |
| `403` | **Stops renewing.** See below |

### When renewal stops

Two situations need an operator, and the log says so as an `ERROR`:

- **`403 renewal refused`**: the device's certificate was superseded, revoked, or
  is unknown to the server. Retrying would not change that.
- **The certificate expired**: an expired certificate cannot authenticate a
  renewal.

The fix for both is a new bootstrap file and `keystone enrol --replace`. After a
`403` the current certificate still works until it expires; the log gives the
date.

## Enrolment by token claim

A version 2 bootstrap names a claim endpoint and carries a **fleet claim token**.
It does not name the device, so the same file can go on every device of a fleet:

```json
{
  "version": 2,
  "claimUrl": "https://claims.example/ingest-tokens/claim",
  "claimToken": "<16 to 512 printable characters>",
  "tenant": "acme",
  "caPin": "sha256:<64 hex>",
  "expiresAt": "2027-01-01T00:00:00Z"
}
```

- **`caPin`** is optional. With it, the server is trusted through that CA only, as
  in version 1. Without it, through the system roots, which is right for a server
  with a public certificate.
- **`expiresAt`** is optional: a fleet claim token is often long-lived.
- The device ID comes from the device: `--device`, which defaults to
  `KEYSTONE_MQTT_DEVICE_ID`.

```bash
cd /var/lib/keystone
sudo -u keystone keystone enrol --bootstrap /var/lib/keystone/bootstrap.json \
  --dir /var/lib/keystone/enrol --device pi-1
```

The bootstrap can come through a pipe, so the fleet's claim token never lands
on the device's disk: `--bootstrap <(your-secret-tool get fleet-bootstrap)`.
It is read once. Before v0.15 a pipe hung the command: it read the bootstrap
twice, and the second read waited forever for a writer. Either kind of
bootstrap, certificate or claim, can come this way.

What it does:

1. Checks the bootstrap and the device ID, and refuses a directory that already
   holds an identity unless `--replace` is given.
2. Writes a random **nonce** to `.claim-nonce` in the directory and syncs it,
   before any request.
3. Sends `POST {claimUrl}` with `Authorization: Bearer <claimToken>` and
   `{"entity_key": "<device>", "nonce": "<nonce>"}`.
4. On `201`, checks that the answer is for this device, then writes the token
   (`device.token`, `0600`) and the rest of the answer (`identity.json`, `0600`,
   without the token) as a new generation.
5. Deletes the nonce and the bootstrap file.

| Answer | What `keystone enrol` does |
|---|---|
| `201` | Writes the token, as above |
| `429` | Waits `Retry-After` plus jitter, and asks again |
| Network error, `5xx` | Retries with backoff, 1 s doubling to 30 s, with the same nonce |
| `409` | Stops. The device ID already has a token: revoke it on the server, then claim again |
| `401`, `403` | Stops. The server refused the claim token; a new bootstrap is needed |
| `400` | Stops. The server refused the request as malformed |

**Why the nonce.** The server returns the device token once. If the answer is lost
on the way, or the device dies between receiving it and writing it, the token
exists and nobody holds it, and a second claim for the same device gets `409`. The
nonce makes the claim safe to repeat: it is on disk before the first request, every
retry sends it again, and a server that implements it answers a repeated claim with
the same nonce with a new token instead of `409`, as long as the earlier one was
never used. A device that dies mid-claim and runs `keystone enrol` again finds the
nonce where it left it. A server that does not implement the nonce answers `409`,
and the device needs an operator.

**Plain http** is refused: both tokens would cross the network in the clear.
`--allow-http` accepts it, prints a warning, and exists for a closed lab network
whose claim server has no TLS yet.

With `--enrol-dir` pointing at a token identity, the agent connects to the broker
with the device ID as user name and the token as password. It reads the token file
at **every connection attempt**, so a token replaced on disk is used at the next
reconnect without a restart. Setting `--mqtt-user` to anything but the device ID,
or setting `--mqtt-pass`, `--mqtt-tls-cert` or `--mqtt-tls-key`, refuses the start.
`--mqtt-tls-ca` stays yours to set, for a broker on TLS.

A token does not expire, so there is no renewal: the server revokes it. A revoked
token shows as the broker refusing the connection, which the agent reports as a
[refused identity]({{% relref "/control-planes/mqtt#a-refused-identity" %}}).

```text
/var/lib/keystone/enrol/
├── current -> gen-1796000000000000000
└── gen-1796000000000000000/
    ├── device.token      0600, the password
    ├── identity.json     0600, the server's answer without the token
    └── enrolment.json    claim URL, pin, tenant, device, kind "token"
```

## Sharing the identity with a component

One device, one identity. A component that talks to the same broker, such as an
updater with a connection of its own, should use the device's identity rather than
enrol again; with a token it could not, since the server answers `409` to a second
claim for the same device.

A recipe asks for it:

```toml
[lifecycle.run]
device_identity = true
```

The component, its install hook and its shutdown hook then receive:

| Variable | With a token | With a certificate |
|---|---|---|
| `KEYSTONE_DEVICE_ID` | the device ID | the device ID |
| `KEYSTONE_TENANT` | the tenant | the tenant |
| `KEYSTONE_DEVICE_TOKEN_FILE` | path of `device.token` | — |
| `KEYSTONE_DEVICE_IDENTITY_FILE` | path of `identity.json` | — |
| `KEYSTONE_DEVICE_CERT_FILE` | — | path of `device.crt` |
| `KEYSTONE_DEVICE_KEY_FILE` | — | path of `device.key` |
| `KEYSTONE_DEVICE_BROKER_CA_FILE` | — | path of `broker-ca.pem` |

**Paths, never values.** A value in the environment is inherited by every child of
the component and readable in `/proc/<pid>/environ`. The paths are absolute and go
through `current`, so a component that reads the file at each connection sees a
renewal or a new token without a restart.

**Processes only**, and only on an agent started with `--enrol-dir`. Either way the
apply is refused rather than the component started without what it asked for.

A component that does not ask sees none of this, and **no component inherits the
agent's own MQTT credentials**: `KEYSTONE_MQTT_PASS` and `KEYSTONE_MQTT_TLS_KEY`
are removed from the environment every component, health check and hook receives.
Until v0.15 they were inherited like the rest of the agent's environment. The
dynamic loader's `LD_PRELOAD`, `LD_LIBRARY_PATH` and `LD_AUDIT` are removed too,
since v0.20.0.

## What the enrolment does not touch

The broker CA goes only to the MQTT connection. It is never added to
`KEYSTONE_TRUST_BUNDLE`, and the agent refuses to start if the two share a key
(see [Signing](../signing/#the-trust-bundle-is-for-code-only)). `keystone enrol`
runs the same check and warns at once if the result would be refused.

## Not covered

- **The broker's certificate** is checked against the system clock, not the
  agent's. A device with no RTC should get its time before connecting.
- **A token is a bearer secret.** Whoever copies `device.token` is the device until
  the server revokes it. A certificate's key is used to prove possession at every
  connection and is replaced at every renewal; that is why it is the stronger kind.
- **A component running as another user** (`[lifecycle.run.security] user`) cannot
  read the identity files: they are `0600`, owned by the agent's user, in a `0700`
  directory. `device_identity` works for components that run as the agent's user.
- **Revocation** is the server's business. With a certificate the agent learns of
  it only as a `403` at renewal time, or as the broker refusing the certificate in
  the TLS handshake; with a token, as the broker refusing the connection. The
  agent reports both refusals in `keystone_mqtt_identity_rejected` and retries
  only every 7.5 to 15 min. Nothing on the device checks a revocation
  list.
