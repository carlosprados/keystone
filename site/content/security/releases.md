+++
title = "Verifying a release"
weight = 43
description = "What ships alongside the binaries, and how to check it before you install."
+++

Keystone asks you to sign everything it installs. It would be hard to defend if
it did not sign itself.

From **v0.9.0** every release carries, beside the archives:

| File | What it is |
|---|---|
| `checksums.txt` | SHA-256 of every other file in the release |
| `checksums.txt.bundle` | Sigstore bundle: signature, certificate and transparency-log entry in one file |
| `checksums.txt.sig`, `checksums.txt.pem` | The same signature in detached form |
| `keystone_<version>_linux_<arch>.tar.gz.sbom.json` | SPDX 2.3 inventory of the modules inside that archive |

## Why the signature is not the checksum

`checksums.txt` proves **integrity**: the bytes you downloaded are the bytes
that were published. It proves nothing about *who* published them — whoever can
replace an archive can replace the checksum file sitting next to it.

The signature proves **provenance**: these bytes were produced by this
repository's release workflow, running on a tag. That is the property that
matters for a deployment agent, because whoever controls the agent controls
everything it installs afterwards.

There is no private key anywhere in this. Signing is keyless: the workflow
exchanges a short-lived OIDC token for a certificate that names it, signs, and
the certificate expires. The signature is recorded in Sigstore's public
transparency log, which is what makes a forgery **detectable** rather than
merely hard.

## Checking it

Needs [cosign](https://docs.sigstore.dev/cosign/installation/).

```bash
VERSION=v0.9.0
BASE=https://github.com/carlosprados/keystone/releases/download/$VERSION

curl -fsSLO $BASE/checksums.txt
curl -fsSLO $BASE/checksums.txt.sig
curl -fsSLO $BASE/checksums.txt.pem
curl -fsSLO $BASE/keystone_${VERSION#v}_linux_amd64.tar.gz

cosign verify-blob checksums.txt \
  --bundle checksums.txt.bundle \
  --certificate-identity-regexp '^https://github\.com/carlosprados/keystone/\.github/workflows/release\.yml@refs/tags/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

sha256sum --check --ignore-missing checksums.txt
```

The detached pair is published too, and verifies the same signature:

```bash
cosign verify-blob checksums.txt \
  --signature checksums.txt.sig \
  --certificate checksums.txt.pem \
  --certificate-identity-regexp '^https://github\.com/carlosprados/keystone/\.github/workflows/release\.yml@refs/tags/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Current cosign deprecates `--signature` and `--certificate` in favour of
`--bundle`, so prefer the first form; the pair is kept for anything already
written against it.

The first command answers *"did this repository's release workflow produce this
list?"*; the second answers *"is my download on that list?"*. Both, in that
order, or neither is worth much.

**Pin the identity.** Dropping `--certificate-identity-regexp` makes the
verification accept a signature from any workflow in any repository, which
passes just as happily against an attacker's fork. Verifying against an
unpinned identity is theatre.

## The SBOM

One SPDX 2.3 document per archive, produced by
[syft](https://github.com/anchore/syft), listing every Go module compiled into
the binaries inside it.

```bash
# Which version of a dependency is in this build?
jq -r '.packages[] | "\(.name) \(.versionInfo)"' \
  keystone_0.9.0_linux_amd64.tar.gz.sbom.json | sort

# Does the CVE that just landed affect us?
grep -i golang.org/x/crypto keystone_0.9.0_linux_amd64.tar.gz.sbom.json
```

The SBOMs are listed in `checksums.txt`, so the signature covers them too.

A Go binary already embeds its own module list — `go version -m keystone` shows
it — but that is not a format a scanner, an auditor or a customer can consume,
and it requires having the binary to hand rather than the release page.

## Known vulnerabilities

From **v0.21.1** no release ships a binary with a known vulnerability that its
code can reach. [govulncheck](https://go.dev/doc/security/vuln/) scans the three
binaries, `keystone`, `keystonectl` and `keystoneserver`, against the Go
vulnerability database:

- before the tag is created, by `task release:tag`, on the commit being tagged.
  A tag cannot be moved, so a finding has to stop the release there;
- again in the release workflow, before anything is built for publication;
- on every pull request and every merge to `main`;
- every Monday, because new advisories arrive while the code stands still.

The scans of `main` and of pull requests also publish their findings as
alerts in the repository's **Security → Code scanning** tab. Each alert points
at the `go.mod` line that picks the vulnerable version, the module's require
line or the `toolchain` line for the standard library, and closes on the first
scan that no longer finds it.

Any finding fails the step. There is no list of accepted findings: a
vulnerability is fixed before the release, by moving the dependency or the Go
toolchain that `go.mod` pins.

The scan reads the binary, not `go.mod`, so it reports only code that is
compiled in and can be called. A module that `go.mod` requires but no binary
reaches is not reported, which is why a Dependabot alert on such a module can be
noise. The Go standard library is judged too, at the version that built the
binary. Run it locally with `task vuln`; it needs the network.

## What the workflow runs

The signature vouches for whatever the release workflow ran, so what it runs is
fixed too. From **v0.21.0** every third-party action in `.github/workflows` is
pinned to a commit SHA, with its version in a comment, and GoReleaser to an
exact version. A tag moved upstream, by its owner or by whoever took over the
account, cannot change what builds and signs a release. Dependabot proposes
updates to those pins as pull requests, reviewed like any other change.

## What this does not prove

- **Not that the build is reproducible.** The signature says these bytes came
  from that workflow, not that you would get the same bytes by rebuilding the
  source yourself.
- **Not that the source is sound.** Provenance is not review. A signed release
  of a compromised commit verifies perfectly.
- **Not that a release is free of vulnerabilities.** It was free of the ones
  known when it was scanned. An advisory published later applies to binaries
  already out; the weekly scan of `main` is what finds it, and the fix is a new
  release.
- **Nothing about releases before v0.9.0.** Earlier tags carry `checksums.txt`
  and nothing else; they cannot be verified retroactively, because the
  certificate has to be minted at signing time.
