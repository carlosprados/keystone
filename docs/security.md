# Security Model

Keystone installs and runs software on edge devices, so it treats recipes and
artifacts as **code** and the control plane as a **privileged surface**. As of
v0.2.1 the agent is **secure by default and fails closed**: if it cannot
authenticate what it is about to run, it refuses to run it. A single escape
hatch, `--insecure-skip-verify`, relaxes verification for local development.

This document describes the trust model, every control, and how to operate the
agent securely.

> Scope note: v0.2.1 closed the six critical findings of the 2026 security
> audit. Some hardening is still open — see [Known limitations](#known-limitations).

---

## Threat model

The attacker we defend against can reach the device over the network and/or
influence the recipes, plans, and artifacts the agent processes. The worst
outcomes we prevent:

- **Remote code execution** via the control-plane API.
- **Running tampered or unauthenticated code** (artifacts or recipe lifecycle
  scripts).
- **Escaping the runtime directory** when writing recipes or extracting archives.
- **Denial of service** through unbounded request bodies or decompression bombs.

Two trust boundaries matter:

1. **The HTTP control plane** — authenticated by a bearer token (or restricted
   to loopback). Anything that arrives through an authenticated request is
   treated as operator-authorized.
2. **The cryptographic trust bundle** (`KEYSTONE_TRUST_BUNDLE`) — the root of
   trust for verifying signatures on recipes loaded from disk and on artifacts.

---

## Controls at a glance

| Surface | Control | Default |
|---------|---------|---------|
| HTTP API bind | Loopback (`127.0.0.1:8080`); non-loopback requires a token | secure |
| HTTP API auth | Bearer token, constant-time compare, `/healthz` and `/readyz` exempt | on when token set |
| Plan submission | Content-only; remote `planPath` rejected | secure |
| Request size | `http.MaxBytesReader`, 413 on overflow (4 MiB) | secure |
| Slowloris | `ReadHeaderTimeout` / `ReadTimeout` / `IdleTimeout` | secure |
| Artifact integrity | Mandatory `sha256` + detached signature, apply **and** restart | secure (fail-closed) |
| Recipe integrity | File-loaded recipes require a detached signature before any hook | secure (fail-closed) |
| Archive extraction | Zip-slip containment, setuid/world-write mode stripping, size cap | secure |
| Recipe name/version | Allowlist validator, no path traversal | secure |
| Process privileges | `[lifecycle.run.security]`: user/group, `no_new_privileges`, capability allow-list | inherits the agent unless declared |
| Schema | Recipe/plan JSON Schema enforced (not best-effort) | secure |
| Signer certificates | Leaf must list codeSigning EKU, and every CA in the chain must allow it | secure (fail-closed) |
| Code vs transport CAs | Refuse to start if the trust bundle shares a key with an MQTT CA or client chain | secure (fail-closed) |
| Device enrolment | `keystone enrol` trusts the server only through the pinned CA (not system roots, not its leaf); the key is generated on the device; an answer for another key or name is not written; `--enrol-dir` values that disagree with explicit `--mqtt-*` settings refuse the start | secure (fail-closed) |
| Signer transition | `--allow-no-eku-signers` / `KEYSTONE_ALLOW_NO_EKU_SIGNERS=true` admits no-EKU signers, logged each time | off |
| Dev escape | `--insecure-skip-verify` / `KEYSTONE_INSECURE_SKIP_VERIFY=true` | off |

---

## HTTP control plane

The REST API can apply plans and run lifecycle hooks, i.e. it can execute
arbitrary code as the agent's user. It is therefore locked down:

- **Bind:** defaults to `127.0.0.1:8080`. Binding any non-loopback address
  (e.g. `--http 0.0.0.0:8080`) **requires** a token; without one the agent
  refuses to start.
- **Token:** set `--api-token` or `KEYSTONE_API_TOKEN`. When set, every endpoint
  except `/healthz` and `/readyz` requires `Authorization: Bearer <token>`, compared in
  constant time. `keystonectl` sends the token automatically from `--token` or
  `KEYSTONE_API_TOKEN`.
- **No `planPath`:** the API accepts plans as uploaded content only. The legacy
  `{"planPath": "..."}` form (which let a caller load an arbitrary server-side
  file) is rejected with `400`.

```bash
# Remote-reachable, authenticated:
export KEYSTONE_API_TOKEN="$(openssl rand -hex 32)"
./keystone --http 0.0.0.0:8080
KEYSTONE_API_TOKEN="$KEYSTONE_API_TOKEN" ./keystonectl --addr http://host:8080 status
```

> HTTP transport-level TLS is not yet built in; terminate TLS at a reverse proxy
> or use the token over a trusted link. MQTT supports TLS natively (see
> [adapters.md](adapters.md)).

### Prefer a tunnel to an exposed port

The usual reason to bind a non-loopback address is wanting to run `keystonectl`
from a laptop. That trade is a bad one: it turns a privileged local surface into
a network one, and without TLS the token travels in plaintext.

`keystonectl --ssh` removes the reason, so the agent can keep listening only on
its own loopback:

```bash
./keystonectl --ssh ops@edge-001 --addr http://127.0.0.1:9180 components
```

`--addr` is resolved on the far side, so it names the agent's own loopback. The
transport is the operator's `ssh` client invoked with `-W`: authentication, host
key verification, `known_hosts`, `ProxyJump` and key handling are SSH's,
following `~/.ssh/config`. **Keystone introduces no key material and no
cryptography of its own here** — the security properties are exactly those of
the operator's existing SSH policy.

Caveats worth stating: it needs the `ssh` binary on the operator's machine, the
device's `sshd` must allow `AllowTcpForwarding` (the default, but sometimes off
on a hardened image), and `--ssh` is Unix-only. It is a confidentiality and
authentication measure for the *link*; the API token still governs what the
request is allowed to do once it arrives.

---

## Artifact integrity

Every artifact a recipe declares is verified on **both** plan apply and
component restart, through one shared code path. By default (fail-closed):

- `sha256` must be present and match the downloaded bytes.
- `sig_uri` (a detached signature) must be present and verify.
- `KEYSTONE_TRUST_BUNDLE` must be configured; the signing cert must chain to it.

Missing any of these aborts the install. The certificate comes from the recipe
(`cert_uri`), `KEYSTONE_LEAF_CERT`, or a sibling file.

The same holds for `file:///path` URIs, which install from a file already on
the device (removable media, an air-gapped plant). A local file is treated as
untrusted as a download: same sha256, same signature. It is copied into the
cache rather than linked, so the medium changing after verification changes
nothing, and only absolute, clean paths with no host are accepted. Reading a
local file gives a plan author nothing a URL did not: whatever is read must
still verify. What it does reveal is whether a path exists, through the error
of a failed install; the contents are never logged.

The file a component runs is the file that was verified. An artifact without
`unpack` is staged into the workdir as a hard link to the cached copy, not as a
copy of it, so a change made to it in place is a change to the cached file, and
the next verification — at the next start — finds it: the artifact is downloaded
again, or the start fails if it cannot be. Finding it takes the `sha256`, which
only `--insecure-skip-verify` makes optional: without one, the cached file is
reused unchecked and the change stays.

```toml
[[artifacts]]
uri      = "https://example.com/hello-linux-amd64"
sha256   = "9f86d0..."
sig_uri  = "https://example.com/hello-linux-amd64.sig"
cert_uri = "https://example.com/leaf.pem"   # optional; else KEYSTONE_LEAF_CERT
unpack   = false
```

---

## Recipe integrity

A recipe's `install` / `run` / `shutdown` scripts are arbitrary shell — the
recipe **is** code. Recipes loaded from a **filesystem path** must therefore be
signed before any hook runs:

- A sibling `<recipe>.sig` (detached SHA-256 signature) must exist.
- A cert is taken from `<recipe>.crt` or `KEYSTONE_LEAF_CERT`, chaining to the
  trust bundle.

Recipes resolved from the **recipe store** (`name:version`, i.e. pushed via the
authenticated API with `keystonectl upload-recipe`) are **not** re-verified:
the API authentication is their trust boundary.

See [Signing walkthrough](#signing-walkthrough) below.

---

## Archive extraction

When an artifact has `unpack = true`, extraction is hardened:

- **Zip-slip:** entries whose path escapes the target directory are rejected.
- **Permissions:** archive-supplied mode bits are masked (`& 0o755`), stripping
  setuid/setgid/sticky and group/other write — a malicious archive cannot drop a
  setuid binary.
- **Decompression bombs:** total uncompressed size is capped
  (`KEYSTONE_MAX_EXTRACT_BYTES`, default 2 GiB).

---

## Input handling

- **Recipe `name`/`version`** are validated against an allowlist
  (`[A-Za-z0-9._+-]`, no `..`, no separators) before they become filesystem
  paths, preventing traversal out of `runtime/`.
- **Recipe and plan schemas** are enforced (the JSON Schema result is no longer
  discarded); malformed documents are rejected at load.
- **Request bodies** are capped (`KEYSTONE_MAX_REQUEST_BYTES`, default 4 MiB).

---

## The `--insecure-skip-verify` escape hatch

For local development and the bundled demo, `--insecure-skip-verify` (or
`KEYSTONE_INSECURE_SKIP_VERIFY=true`) disables the mandatory artifact and recipe
verification. The agent logs a loud warning at startup. **Never use it in
production** — it turns the fail-closed posture back into fail-open.

---

## Signing

Signatures are **Ed25519 (the default), RSA (PKCS#1 v1.5) or ECDSA (ASN.1)**,
and the signed message is always the file's **32-byte SHA-256 digest**. For Ed25519 that means
the digest is the message: the scheme is **not** Ed25519ph, because Ed25519
already hashes its input with SHA-512 internally. Signer and verifier must agree
on that exactly, so it is stated here rather than inferred from the code
(`internal/security/verify.go`, `internal/signing`).

Ed25519 was added after RSA and ECDSA. An older agent rejects an Ed25519
signature as an unsupported key type — failing closed, which is right — so do
not publish Ed25519 signatures until the fleet runs a build that accepts them.

**The agent verifies and never signs.** `internal/signing` is linked only into
`keystonectl`; `internal/signing.TestAgentDoesNotLinkSigning` fails the build if
`cmd/keystone` ever pulls it in. A device that could sign would hand an attacker
who took it a head start on forging updates for the rest of the fleet.

```bash
# Sign, checking key and certificate agree before writing anything.
keystonectl sign --key signer.key --cert signer.pem com.example.api.recipe.toml

# Verify exactly as the agent will. Run this in CI on every publication.
keystonectl verify --trust-bundle ca.pem com.example.api.recipe.toml
```

Dataset manifests are signed the same way, through `keystonectl manifest
new|sign|verify`; `manifest verify --since` additionally applies the anti-replay
rule an agent enforces.

## Keystone's own releases

Everything above is about what the agent installs. The agent itself is a
supply-chain risk of the same kind — whoever replaces the agent controls every
deployment that follows — so from **v0.9.0** each release carries:

- **A signature over `checksums.txt`** (`.sig` + `.pem`), made keyless with
  cosign through the Actions OIDC token, and recorded in Sigstore's
  transparency log. `checksums.txt` alone proves integrity; the signature is
  what proves the bytes came from this repository's release workflow.
- **An SPDX 2.3 SBOM per archive**, produced by syft, listing every Go module
  compiled in. Covered by the same signature, because the SBOMs are listed in
  `checksums.txt`.
- **No known vulnerability its code can reach** (from **v0.21.1**). govulncheck
  scans the three binaries before the tag is made, again in the release
  workflow, on every PR and weekly. Any finding stops the release; there is no
  list of accepted findings. Findings on `main` and on PRs also appear as code
  scanning alerts under the repository's Security tab. `task vuln` runs it locally.

There is no key material to hold: the signing identity is the workflow, and the
certificate is short-lived. The verification commands, and what this does and
does not prove, are in
[Verifying a release](../site/content/security/releases.md).

### Devices without a reliable clock

A gateway with no RTC boots at 1970, so every valid certificate reads "not yet
valid" and the device rejects everything it needs — sometimes before it can
reach NTP at all. Ignoring validity is not an option: expiry is what limits a
compromised signer, and disabling it lets an attacker who can set the clock back
revive a certificate you revoked.

The agent therefore keeps its own lower bound on the current time, from evidence
rather than trust: the binary's build timestamp (it cannot run before it was
built) and a high-water mark persisted in `runtime/state/clock`. Certificate
validity is judged against the later of that and the system clock, so putting a
clock back achieves nothing.

| `--clock-policy` | Behaviour |
|---|---|
| `high-water` (default) | Verify against the later of system clock and evidence |
| `strict` | Refuse to verify while the clock is behind the evidence; the error is retryable (HTTP 503) because NTP fixes it |

There is no policy that ignores expiry. `/healthz` reports `clock_trusted` and
`clock_source`, and `keystone_clock_trusted` exports the same thing — worth an
alert, because a device on approximate time looks healthy in every other way.

## Signing walkthrough

A dev helper generates a throwaway CA and signs files for you:

```bash
# 1. Generate a dev CA + leaf and sign the example recipe.
scripts/dev-sign.sh configs/examples/com.keystone.server.recipe.toml

# 2. Point the agent at the trust material and run it SECURELY (no skip flag).
export KEYSTONE_TRUST_BUNDLE=configs/trust/ca.pem
export KEYSTONE_LEAF_CERT=configs/trust/leaf.pem
task build
./keystone --http 127.0.0.1:8080

# 3. Apply the signed plan.
./keystonectl apply configs/examples/plan.toml
```

For production, replace the dev CA with your real signing CA and keep private
keys off the device. The keys generated by `dev-sign.sh` are gitignored and must
never reach production. For the raw OpenSSL commands see
[configs/trust/README.md](../configs/trust/README.md).

---

## Configuration reference

### Flags (agent)

| Flag | Default | Purpose |
|------|---------|---------|
| `--http` | `127.0.0.1:8080` | HTTP listen address (`""` disables). Non-loopback needs a token. |
| `--api-token` | _empty_ | Bearer token for the API (or `KEYSTONE_API_TOKEN`). |
| `--insecure-skip-verify` | `false` | Disable mandatory artifact/recipe verification (dev only). |

### Environment variables (security-relevant)

| Variable | Purpose |
|----------|---------|
| `KEYSTONE_API_TOKEN` | Bearer token for the HTTP API; required for non-loopback bind. |
| `KEYSTONE_INSECURE_SKIP_VERIFY` | `true` disables artifact/recipe verification (dev only). |
| `KEYSTONE_TRUST_BUNDLE` | CA bundle (PEM) that signatures must chain to. |
| `KEYSTONE_LEAF_CERT` | Default signing certificate when not provided per-recipe/artifact. |
| `KEYSTONE_MAX_REQUEST_BYTES` | Max HTTP request body (default 4 MiB). |
| `KEYSTONE_MAX_EXTRACT_BYTES` | Max uncompressed size per archive (default 2 GiB). |

The full environment table is in the [README](../README.md#environment-variables).

---

## Deploying with systemd

The reference unit (`configs/systemd/keystone.service`) runs the agent as a
dedicated non-root user with a hardened sandbox (`NoNewPrivileges`,
`ProtectSystem=strict`, `ProtectHome`, `PrivateTmp`). It loads
`/etc/keystone/keystone.env` for `KEYSTONE_API_TOKEN` and trust paths so the
remotely-reachable API is authenticated. Review and adjust before production.

---

## Process privileges

By default a process component inherits everything from the agent: same uid, same
capabilities, `NoNewPrivs=0`. When the agent runs as root — which it usually must,
to install services — so does every component. A recipe closes that with:

```toml
[lifecycle.run.security]
user = "svc:svc"                                # "user", "uid", "user:group" or "uid:gid"
no_new_privileges = true                        # PR_SET_NO_NEW_PRIVS
capabilities = ["CAP_NET_BIND_SERVICE"]         # allow-list; [] means none at all
```

This is the equivalent of `User=`, `NoNewPrivileges=` and `AmbientCapabilities=`
in a systemd unit, and the names are the same, so an existing unit can be copied
across.

**Applies to process components only.** Containers are confined through
`[lifecycle.run.container]`; declaring `[lifecycle.run.security]` on a container
component is an error, as is setting `container.user` / `container.privileged` on
a process component. A restriction is never accepted and ignored.

### How it is enforced

Dropping the capability bounding set and setting `PR_SET_NO_NEW_PRIVS` are
per-process and irreversible, so they cannot be done in the agent — it would
confine the agent itself and everything it later starts. Instead the agent
re-executes its own binary as a shim (`keystone --privdrop-exec …`), which
reduces its privileges, **verifies the result**, and only then `exec`s the
component. The `exec` keeps the same PID, so supervision, metrics and
`GET /v1/components` are unaffected.

Order matters and follows systemd's: keep capabilities across the uid change,
close the bounding set (while `CAP_SETPCAP` is still effective), switch group and
user, narrow the capability sets, raise the survivors into the *ambient* set so
they survive `exec`, set `no_new_privileges`, verify, exec.

### Fail-closed

If any requested restriction cannot be applied, the component does **not** start:
the shim exits non-zero and the failure is reported like any other start failure.
An unconfined process is never the fallback. Verification is done against the
kernel — `getuid`, `capget`, `PR_CAP_AMBIENT_IS_SET`, `PR_GET_NO_NEW_PRIVS` — not
against the fact that the syscalls returned 0.

Two cases are worth knowing:

- **Asking for a capability the agent does not hold** fails: a process can only
  ever narrow its own capabilities. Run the agent with that capability, or drop it
  from the recipe.
- **A non-root agent cannot narrow the bounding set** (`PR_CAPBSET_DROP` needs
  `CAP_SETPCAP`). With `no_new_privileges = true` this is logged and accepted,
  because the bounding set can only be exploited by an `execve` that grants
  privileges, which is precisely what `no_new_privileges` forbids. Without
  `no_new_privileges` the hole is real and the component is refused.

### Verifying it on a device

```console
$ grep -E 'Uid|Gid|CapEff|CapBnd|CapAmb|NoNewPrivs' /proc/<pid>/status
Uid:	65534	65534	65534	65534
Gid:	65534	65534	65534	65534
CapEff:	0000000000000400      # CAP_NET_BIND_SERVICE only
CapBnd:	0000000000000400
CapAmb:	0000000000000400
NoNewPrivs:	1
```

---

## Credentials components do not inherit

A process component, its health checks and its hooks inherit the agent's
environment minus `KEYSTONE_MQTT_PASS` and `KEYSTONE_MQTT_TLS_KEY`, the agent's own
credentials to its control plane, and minus the loader's `LD_PRELOAD`,
`LD_LIBRARY_PATH` and `LD_AUDIT` (since v0.20.0). Before v0.15 they were inherited, so every
component of an agent configured by environment could read the MQTT password.

A component that needs to reach the same broker asks for the device's identity
with `[lifecycle.run] device_identity = true` and receives `KEYSTONE_DEVICE_*`
variables holding **paths** to the enrolled credentials, never their values. See
`site/content/security/enrolment.md`.

## Known limitations

Honest list of what is **not** yet covered (tracked as follow-ups):

- **Container confinement:** `--container-policy=strict` (since v0.21.0)
  refuses privileged containers, the host network and bind mounts of host
  control paths, but the default is `permissive`, which runs them and warns. See
  `site/content/security/secure-defaults.md` for what counts. Beyond that, a
  container is confined only by what `[lifecycle.run.container]` declares.
- **State snapshot integrity:** the snapshot in `runtime/state` is written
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

Treat the device's local filesystem and the broker's ACLs as part of your trust
boundary until these are closed.
