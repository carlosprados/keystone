+++
title = "Artifacts"
weight = 34
description = "Downloading, verifying and caching, on a network that drops."
+++

An artifact is a file a component needs before it can run: a binary, a tarball, a
config bundle. Getting them onto an edge device is its own problem — the link is
slow, expensive and unreliable.

## The download path

```mermaid
flowchart TB
    A["artifact in the recipe"] --> B{"in the cache?"}
    B -- "no" --> D["download<br/>resume + retry"]
    B -- "yes" --> V["verify"]
    D --> V
    V --> S{"sha256 matches?"}
    S -- "no" --> X["fail the apply"]
    S -- "yes" --> G{"signature valid?"}
    G -- "no" --> X
    G -- "yes" --> U["unpack if requested"]
    U --> W["component workdir"]
```

**Resume.** Interrupted downloads continue with a range request instead of
starting over. On a metered link that is the difference between a successful update
and a stalled fleet.

**Retry with backoff.** Transient failures are retried; the whole operation is
bounded by `KEYSTONE_ARTIFACT_DOWNLOAD_TIMEOUT` (default 30 m).

**Shutdown and timeout keep the progress.** A download still running when the
agent shuts down ends at once, and so does one that reaches the timeout. Either
way the partial file stays, and the next attempt resumes from it. Before v0.28.0
a shutdown did not end a download at all, and a timeout deleted the partial file:
an artifact that took longer than the timeout to fetch started from zero every
time and never arrived. A server that ignores range requests still sends the whole
file again.

**An installed copy stands in for a missing cache.** When the cache no longer
holds an artifact the working directory already has, the agent does not download
it again:

- A staged artifact is reused if the file in the working directory has the sha256
  the recipe declares, and it is linked back into the cache for rollbacks.
- An unpacked one is reused if the working directory records that it was installed
  from that sha256 and its unpack marker is there. Otherwise it is downloaded.

The recipe's digest is what vouches for those bytes, as it does for a delta. The
artifact's detached signature is not fetched again: it was checked when the bytes
were installed. Up to v0.29.0 the GC deleted the cache of every recipe a plan named
from the store (`name:version`, which is what a campaign sends). The next install
then downloaded the artifact again, and failed once a signed URL had expired: a
device with an intact binary was left unable to start it.

**Headers.** Per-artifact headers let you fetch from an authenticated store, and
`github_token` sets the right `Authorization` for private GitHub release assets.

## Verification is mandatory

Both the SHA-256 **and** a detached signature must be present and valid. There is
no "warn and continue" mode: a failed check fails the apply, on both the apply and
the restart path.

The only way out is `--insecure-skip-verify`, which logs a loud warning at startup
and exists for local development. See
[Secure defaults](../../security/secure-defaults/).

## Unpacking

`unpack = true` extracts into the component's working directory, with several
protections that matter when the archive comes off the network:

- **Zip-slip containment** — entries that escape the target directory are refused.
- **Mode stripping** — setuid, setgid and world-writable bits are removed.
- **Size cap** — `KEYSTONE_MAX_EXTRACT_BYTES` (2 GiB by default) bounds the
  decompressed size, so a small archive cannot fill the disk.

## Staging into the workdir

An artifact without `unpack` appears in the component's working directory under
its file name, as a **second name for the cached file** — a hard link, not a
copy. The cache keeps the file to verify it and to reuse it; the workdir is
where the component finds it. With a link, both are the same bytes on disk.

It used to be a copy, and the copy cost more than the disk it took:

| | Copy (before) | Link |
|---|---|---|
| Disk per staged artifact | twice its size, on filesystems without reflinks (ext4) | once |
| Every start (apply, component restart, agent restart) | the artifact copied again | nothing written |
| Staging over a running executable | fails: `text file busy` | works |
| While it happens | the file is empty, then partial | the old file or the new one |

Measured on a device running four components on ext4: 934 MiB of artifacts
were stored twice, and restarting one component rewrote 636 MiB of them.

The last two rows matter on the resume after an agent restart. A survivor that
is about to be adopted is still running its executable when that executable is
staged again; a copy cannot open it for writing, so the apply failed and the
survivor was reaped. The new name is made under a temporary name in the same
directory and renamed over the old one, so a running process keeps what it has
and a reader never sees a file in between.

**An artifact is immutable.** A component that wants to change one copies it
out first. Writing into it in place now writes into the cache too. When the
recipe declares the artifact's `sha256`, the next start finds the digest wrong,
downloads the artifact again and stages it fresh; a device that cannot reach the
artifact's URI at that point fails the start, as it would for any artifact that
does not verify. The `sha256` is mandatory unless the agent runs with
`--insecure-skip-verify`. Without it, the cache reuses its file unchecked, so the
write stays and every later start runs it. Restaging a copy used to undo such a
write at every start, silently.

The permission bits and the owner of the file being replaced carry over, so an
executable bit set by an install hook — which runs once per workdir and script — survives a
fresh download of the artifact.

Where a link is not possible — `runtime/components` on another filesystem than
`runtime/artifacts`, or a filesystem without hard links — the artifact is
copied instead, still to a temporary name and renamed into place, and the agent
logs `cannot hard-link … copying it instead`.

### Going back to an older agent

The cached file a workdir links to lives in its version's `.staged/`
subdirectory (`runtime/artifacts/<recipe-name>/<version>/.staged/`, with an
index of its own), not at the top of the version's directory, where the cache
used to keep it. That is for going back to an agent from before linking — by
hand, or by the self-update gate rolling back a version that failed.

Such an agent stages by opening the workdir file for writing, truncating it,
and copying its cached file into it. Had it found its cached file where it used
to keep it, that file would be the workdir file itself: truncating the one would
empty both, and the copy would read nothing, leaving every staged artifact
empty. As it is, it finds no cached copy, downloads one of its own, and writes
the same bytes into the shared file. So going back to an older agent downloads
every staged artifact again, and **their URIs have to be reachable** for it to
start its components. If they are not, its plan fails and every component stays
stopped until the agent next starts with them reachable. Back on a newer agent,
those extra copies are removed, and going forward needs no download, network or
not.

The other way round costs nothing: the first start after upgrading from an
agent that copied moves its cached copies into `.staged/` — a rename, not a
download — and replaces the copies in the workdir with links to them.

Artifacts with `unpack` are never linked, so they stay where they were, which
is also where a [delta download](#delta-downloads) looks for its base.

## Delta downloads

An artifact can opt into being **patched** instead of downloaded whole. The agent
takes the copy of a previous version it already has, applies a patch fetched from a
delta server, and checks the result against a digest the recipe declares.

```mermaid
flowchart TB
    A["artifacts.delta<br/>in the recipe"] --> B{"previous version<br/>on disk?"}
    B -- "no" --> F["full download"]
    B -- "yes" --> C["decompress it<br/>to the base tar"]
    C --> D["GET the patch"]
    D --> E{"result matches<br/>the declared sha256?"}
    E -- "no" --> F
    E -- "yes" --> U["unpack"]
```

**The patch transforms the uncompressed tar, not the archive.** This is the whole
design, and it is forced by gzip: one changed byte reshuffles the stream, so a patch
between two `.tar.gz` files is worth nothing. Measured on two adjacent Keystone
releases:

Both rows are measured against the same yardstick: the 13.4 MB `.tar.gz` the agent
would otherwise have downloaded.

| Patch computed over | Size | Share of the download it replaces |
|---|---:|---:|
| The `.tar.gz` as published | 13.1 MB | 98 % |
| The same tar, uncompressed | **1.0 MB** | **8 %** |

So the agent decompresses the cached archive to recover the base, patches that, and
unpacks the result. Nobody has to publish anything in a new format — the `.tar.gz`
stays exactly as it is, and the uncompressed form only ever exists on the device.

**Do not expect a fixed saving.** The 8 % above is two adjacent releases. Across a
release that changed the Go toolchain the same measurement gives 6.3 MB — 47 % of
the archive, still a saving but a far smaller one. Go binaries relayout far more
than the size of the source change suggests.

**None of this is novel, and that is the point.** Shipping an update as a patch
verified against a signed digest of the *result* is how Android A/B OTA works, and
Chrome (Courgette), Debian (debdelta), OSTree static deltas and RAUC all do a
version of the same thing. The parts that are specific to Keystone are narrow: the
patch is taken over the uncompressed archive so that no publishing format has to
change, and the digest that gates the result rides in the recipe — which is already
signed — instead of in a separate manifest with its own key and its own signing
step. If this looks unusual, it is only in what it *avoids* adding.

**There is no handshake.** The agent knows both digests — it hashes the base itself,
and the target digest comes from the recipe — so the patch location is determined:

```
{server}/delta/{sha256 of the base tar}/{sha256 of the target tar}
```

One `GET`. No manifest, no heartbeat, no device registration. Any server exposing
that route works; [ota-updater](https://github.com/carlosprados/ota-updater) does.

**A 404 does not mean "no".** Computing a patch is expensive — about ten seconds
for a 34 MB artifact — so the first request for a pair nobody has asked for yet
finds nothing cached, answers 404 and starts the work in the background. Taking
that at face value would mean a lone device never gets a patch at all: it would
fall back every time, and only a *second* device would find the result. The agent
therefore retries a not-found a few times over about a minute before giving up.
Any other error is final and falls back immediately.

**What verifies the result.** The `sha256` in `[artifacts.delta]`, which is
trustworthy because the recipe carrying it is signature-verified against the trust
bundle before any of it is acted on. No second signature has to be published.

Worth being explicit about the difference: on the full-download path the artifact's
own detached signature proves the *publisher* signed those bytes; on this path the
attestation comes from whoever signed the recipe. Where one trust bundle covers
both, the assurance is the same. Where a deployment deliberately relies on a
separate artifact-publisher key, opting an artifact into deltas moves that trust —
which is why it is off unless a recipe asks for it, per artifact.

**Every failure falls back to the full download**, and none of them fails the apply:
no previous version on disk (a first install), a server holding no patch from this
particular base, a patch that does not apply, a result whose digest does not match,
or a patch format this build does not implement. The last one is why the recipe can
name a `format`: a server that moves to another encoding produces a log line saying
so, rather than feeding bytes to the wrong decoder.

Current limits, deliberately:

- Only artifacts with `unpack = true`. A single file staged verbatim is not covered.
- One base is tried — the most recently written version on disk. Jumping backwards
  across several releases falls back to the full download rather than hunting.
- The delta server is an extra service someone has to run. It is never required:
  an artifact with no `[artifacts.delta]` behaves exactly as it always has, and an
  agent that predates the field ignores it and downloads normally.
- **Patching is done in memory.** The base, the patch and the result are all held
  at once, so peak usage is roughly twice the uncompressed archive. Saving link
  bandwidth costs device RAM, which is the trade to check before enabling it on a
  small box.
- The reconstructed tar is written next to the cached archive and removed with the
  rest of that version's directory by the usual GC, so a patched install briefly
  needs room for both.

## The cache

Artifacts live in `runtime/artifacts/<recipe-name>/<version>/` — the ones staged
into the workdir in its `.staged/` subdirectory, see
[Going back to an older agent](#going-back-to-an-older-agent) — and are reused
across applies: re-applying a plan downloads nothing.

Two mechanisms keep it bounded:

- **GC**: after a successful apply, directories not referenced by the current plan
  are removed. Referenced means a recipe version the plan runs, or the download
  cache of a dataset one of those recipes declares
  (`runtime/artifacts/datasets/<name>/`); the cache of a dataset no recipe in the
  plan declares goes too. Only after a successful apply: after a failed one the
  cache is left as it is, because the rollback that follows restores the
  previous plan from it and must not need the network, or the artifact URLs, to
  do so.
- **Datasets**: a dataset's cache keeps its current payload only. Each refresh
  downloads a new one and drops the rest; going back to an earlier version of a
  dataset uses its unpacked directory under `runtime/datasets/`, never this cache.
- **Budget**: `KEYSTONE_ARTIFACT_CACHE_LIMIT_BYTES` (default 2 GiB), checked after
  each successful apply across every index in the cache, evicts oldest first
  once exceeded. It never evicts what the plan in force uses: those files are
  what a restart or a rollback restores from, and a staged one is hard-linked
  into its workdir, so removing it would free nothing. When the plan in force
  alone is over the budget, the agent logs a warning and evicts nothing. Before
  v0.14.1 the budget read an index nothing wrote and never evicted anything.

Version the directory, not the file: keeping `<version>` in the path is what lets a
rollback reuse the previous artifact without downloading it again.

A staged artifact shares its file with the workdir (see
[Staging into the workdir](#staging-into-the-workdir)), so removing a version's
cache directory frees nothing while its workdir still names the files; the
space goes when the last name does.

That is why the workdirs follow the same rule. After a successful apply, every
`runtime/components/<recipe-name>/<version>/` the plan in force does not run is
removed, and the log names each one. After a failed apply nothing is, for the
same reason as the cache. Before v0.22.0 the workdirs were never removed: a
device that took regular updates kept a full copy of every version it had run,
and the cache's GC freed nothing for the staged files those copies still
linked. A rollback never needed them, since installing a version goes through
the cache and not through an old workdir.

## Keeping earlier versions

`--keep-versions N` (`KEYSTONE_KEEP_VERSIONS`, default `1`) keeps the N versions
of each recipe that ran before the current one, cache and workdir both, and the
collection above spares them. Going back to one of them is applying a plan that
runs it, as for any update, and it then needs no network and no reinstall: the
cache already holds the archive, the workdir holds it unpacked, and its install
script has run. `0` keeps nothing but the plan in force.

A recipe can set its own N with `keep_versions` in `[lifecycle.install]`, which
overrides the flag for that recipe only: a 300 MB build and a 1 MB script should
not share one number.

```toml
[lifecycle.install]
keep_versions = 0   # this build is too large to keep old copies of
```

The value is read from the recipe of the version that is running now, so a new
version can change it, and the change takes effect at the apply that installs it.

- **Which versions.** Only versions that a successful apply ran, newest first, as
  the agent records them in its state. File times are not used, because a device
  without a clock gets them wrong. A version that failed and was rolled back is
  never kept. A recipe the plan no longer uses keeps nothing.
- **Recognised by sha256, not by name.** Each workdir records the sha256 of the
  artifacts it was installed from. A plan that declares other bytes under a kept
  version's name downloads them and installs from scratch.
- **The disk decides before N does.** After each successful apply, while the
  cache plus the kept workdirs take more than `KEYSTONE_ARTIFACT_CACHE_LIMIT_BYTES`,
  the oldest kept version is dropped, cache and workdir together, and the log
  names it. A file linked from the cache into a workdir counts once. The plan in
  force is never dropped. The budget is one for the whole device, whatever N each
  recipe declares. On a device with little flash, give the largest component its
  own `keep_versions`: three kept versions of a 300 MB build take about a gigabyte.
- **Visible before going back.** `GET /v1/components` lists each component's kept
  versions under `retained`, with the sha256 of their artifacts, and
  `keystone_component_retained{name, version}` exports them. A control plane can
  tell from either whether a device can go back without network.

It keeps binaries, not data. Going back to a kept version runs the old build
against whatever data the newer one left: see
[What rollback does not undo](../../concepts/plans/#what-rollback-does-not-undo).
