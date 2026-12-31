# Mirror mode

A registry with an `upstream` is a **pull-through mirror**: a version it does
not have is fetched from the upstream on first request, verified, stored, and
served from the mirror from then on — also while the upstream is down.

```yaml
# registry.yaml
listen: ":5000"
storage: /var/lib/mockly-registry
upstream:
  url: https://mockly-packs.dever.dk
```

or, for a quick trial, `mockly registry serve --upstream https://mockly-packs.dever.dk`.

Use a mirror to keep builds working when the upstream is unreachable, to keep
pack traffic inside your network, to put your own access control in front of
an upstream, or to host your own packs and third-party ones behind one
hostname.

## What clients see

Clients name the **mirror's** host in their references; they never need to
know it is a mirror, and never need the upstream's credentials.

```yaml
packs:
  - ref: mockly-registry.acme.internal/payments-team/payments-api:^1.0.0
```

To send host-less references (`payments-team/payments-api`) to the mirror
instead of the public registry, set
[`MOCKLY_DEFAULT_REGISTRY_HOST`](../packs/using-packs.md#the-default-registry)
on the clients.

A mirrored version is stored **byte for byte** — tarball, `manifest.json` and
`info.json` — so its digests are the same on the mirror as on the upstream.
A `mockly.lock` entry still names the host it was resolved from, though:
pointing a project at the mirror instead of the upstream means resolving it
again (`mockly fetch`), after which the lock records the mirror's host with
the same `integrity` values.

## How a request is answered

**A pack's version list (`index.json`).** The mirror asks the upstream and
serves the upstream's versions merged with whatever of that pack it has
already stored. The upstream's answer — including "no such pack" — is reused
for [`index_ttl`](configuration.md#upstream) (default one minute) before the
upstream is asked again.

A client accepts an `index.json` of at most 10,000 versions. If the merged
list would be longer — a mirror keeps every version it has stored, even ones
the upstream no longer lists — the mirror leaves out **versions only the
upstream has** until it fits: prereleases first, then stable versions, each
oldest first, and never the highest stable version, so `latest` and ranges
over stable versions resolve as they would against the full list. It logs
`the merged index would list more versions than clients accept` at `warn`
with how many it left out. Every version stored on the mirror stays listed. A version left out is still
served: a lockfile pins an exact tag, and fetching an exact tag through the
mirror checks the upstream's own index, not the merged one. Only a range
such as `^1` resolves without it. (Refusing the merge instead would make the
whole pack unusable through the mirror.)

**A version's files.** If the version is stored, it is served from disk; the
upstream is not contacted. If not, the mirror pulls it: it downloads the
manifest, `info.json` and the tarball, checks that the manifest's digest is
the one the upstream's index lists, that the tarball matches the manifest's
digest, and that the tarball is a valid pack built for that name and version —
and only then stores and serves it. The tarball is streamed to the storage
directory and checked from there, never held in memory. Concurrent requests
for the same version share one pull; at most four pulls run at a time. A pull
is refused with `507` while the storage can't take it (below
[`min_free_bytes`](configuration.md#limits), or not writable); versions already
stored are still served.

**Lookups of unknown names.** Asking the upstream about pack names the mirror
knows nothing about — what a client requesting made-up names causes — is
limited to [`max_lookups_per_second`](configuration.md#upstream) (default 20)
and `max_concurrent_lookups` (default 8) at once. Requests over the rate get
`429` with `Retry-After`. Packs already mirrored are not affected.

**Search.** `GET /v1/search` covers only what the mirror has stored — its own
packs and the versions it has mirrored — not the whole upstream.

### While the upstream is unreachable

| Request | Answer |
|---|---|
| A version the mirror has stored | Served as usual. |
| The version list of a pack it has seen before | The last list it saw, from disk. |
| A version it has not stored | `502` — *the upstream registry is unavailable; try again later*. |
| A pack it has never seen | `502`. |
| Publishing a name it has never seen | `503` (see below). |
| Anything about its own, locally published packs | Unaffected. |

A failed upstream lookup is retried after five seconds, so requests during an
outage do not each wait for a timeout. The reason for a failure, with the
upstream's address, is in the mirror's log (`upstream index unavailable`,
`mirror pull failed`), not in the response.

Projects whose packs are locked and already mirrored keep working through an
upstream outage. `mockly update`, and resolving a range for the first time,
need the version list — which the mirror can only serve from its last copy.

## A name belongs to one side

You can publish your own packs to a mirror. To make that safe, every pack name
(`namespace/name`) belongs to **exactly one side** — the mirror or the
upstream — and never both:

- **A pack published on the mirror is local.** It is never looked up on,
  merged with, or pulled from the upstream. Its name is not even sent
  upstream.
- **A pack the upstream has is the upstream's.** It cannot be published to on
  the mirror.

Without this rule either side could shadow the other: someone could publish
`your-team/internal-api` on the upstream and have its versions appear in your
pack (dependency confusion), or a local publish could silently replace a
third-party pack.

What happens when you publish to a mirror:

| The name is… | Result |
|---|---|
| already published locally | Accepted. The upstream is not asked. |
| known to be the upstream's (seen there, or mirrored from it) | `409` — refused. |
| unknown, in a namespace the mirror looks up upstream | The upstream is asked first. It has the pack: `409`. It does not: accepted, and the name is local from now on. It cannot be reached: `503` — never a guess. |
| unknown, in a namespace **not** on the [`namespaces`](#restrict-what-is-looked-up-namespaces) allow-list | Accepted. The upstream is not asked. |

```
Error: pack: localhost:5056 refused localhost:5056/payments-team/payments-api:5.0.0: payments-team/payments-api is an upstream registry's pack (it exists on, or was mirrored from, the upstream), so it can't be published to here — publish under a name the upstream doesn't have

Error: pack: http://localhost:5056/v1/packs/payments-team/another-new/1.0.0: 503 can't confirm that payments-team/another-new is not a pack of the upstream registry, which is unavailable; try again later — localhost:5056 can't take this right now
```

The practical advice: publish your own packs under namespaces the upstream
will never use, and put those namespaces outside the `namespaces` allow-list.
Then publishing never depends on the upstream being up, and your names never
leave the building.

### How ownership is recorded

When the mirror first sees that the upstream has a pack, it writes a marker
before storing or serving anything of it:

```
<storage>/_upstream/v1/packs/<namespace>/<name>/origin.json     the marker
<storage>/_upstream/v1/packs/<namespace>/<name>/index.json      the last version list seen upstream
```

```json
{"upstream":"http://localhost:5055","first_seen":"2026-12-25T01:36:49.795715345Z"}
```

A pack with stored versions and **no marker** is local. `_upstream/` sits
outside `v1/`, so it is never served.

### Restoring or reusing mirror storage

The markers are part of the registry's state:

- **Back up `_upstream/` together with `v1/`.** If the markers are lost, every
  mirrored pack reads as "published here": the mirror stops picking up new
  upstream versions of it, and would accept a local publish under its name.
- **The boundary outlives the `upstream` setting.** A registry started on
  former mirror storage *without* an `upstream` still serves the mirrored
  versions and still refuses to publish to the marked names (`409`).
- **Storage from before markers existed** (versions mirrored by an early
  build) has no markers, so those packs read as local: they keep being served,
  but are no longer merged with or pulled from the upstream. To hand such a
  pack back to the upstream, create its `origin.json` marker — its presence is
  what counts — while the registry is stopped.

## Restrict what is looked up: `namespaces`

```yaml
upstream:
  url: https://mockly-packs.dever.dk
  namespaces: ["mockly", "vendor-*"]
```

With an allow-list, **only** these namespaces are ever looked up on the
upstream (glob patterns, as in a token's `publish` list). A request for any
other namespace is answered from local storage alone — `404` if the mirror
does not have it — and its name is never sent upstream.

Without the list, every namespace may be looked up, which means a typo or a
private pack name requested from the mirror is forwarded to the upstream as a
lookup. Set it whenever you know which upstream namespaces you use.

## An upstream that needs a token

```yaml
private: true
tokens:
  - name: developers
    env: MIRROR_READ_TOKEN
upstream:
  url: https://packs.vendor.example
  token_env: UPSTREAM_TOKEN
```

`token_env` names an environment variable holding a token the mirror presents
to the upstream. Three conditions are enforced at startup:

- the variable is set and non-empty;
- `upstream.url` is `https` (or a loopback address), so the token is never
  sent unencrypted;
- the mirror is `private: true` — **or** `allow_anonymous_proxy: true` is set.

The last one exists because a mirror hands out whatever its upstream token can
read. On a mirror that is not private, that means *anyone who can reach the
mirror* can read everything the token can. That is refused unless you say you
mean it:

```
Error: registry: upstream.token_env is set on a registry that isn't private, so anyone who can reach it could read everything the upstream token can; set private: true, or upstream.allow_anonymous_proxy: true if that is intended
```

Set `allow_anonymous_proxy: true` only when the upstream token grants nothing
more than you are willing to publish to everyone who can reach the mirror —
for example a token that exists only to raise a rate limit.

The mirror's own tokens (`tokens:`) are separate from the upstream's:
clients authenticate to the mirror, the mirror authenticates to the upstream.

## Freshness: `index_ttl`

`index_ttl` (default `1m`) is how long the mirror reuses an upstream version
list before asking again. It bounds how long a version newly published
upstream can stay invisible to `mockly update` through the mirror, and how
often the upstream is asked about packs it does not have.

A request for a *specific* version that the cached list does not contain is
checked against a list at most five seconds old, so an exact reference to a
just-published version resolves without waiting for the TTL.

Raise it to reduce upstream traffic; lower it if teams publish upstream and
consume through the mirror in quick succession. Versions already mirrored are
unaffected by it — they are immutable and served from disk.

## Yanks and removals upstream

The upstream is the authority on its own packs. The mirror's `index.json`
for an upstream pack carries the upstream's `yanked`, `yanked_reason`,
`removed` and `deprecated`, for mirrored versions too, so they reach clients
within `index_ttl`. Yanking, deprecating or removing an upstream pack *on the
mirror* is refused with `409`: do it on the upstream.

When the upstream **removes** a version, the mirror deletes its own pulled
copy as soon as it sees the removal (the next upstream lookup after
`index_ttl`), keeps a tombstone of its own, and answers `410` with the reason
for its files — logged as an `audit` line with `action=remove`. Set

```yaml
upstream:
  honor_removals: false
```

to keep serving a copy pulled before the removal instead; it is then listed as
yanked, not removed. A version that was never pulled answers `410` either way.

## Operating a mirror

- **Outbound access.** The mirror needs to reach the upstream; it honours
  `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY`.
- **Disk.** Storage grows with every distinct version requested; nothing is
  evicted.
- **Metrics.** `mockly_registry_mirror_pulls_total{result="ok|not_found|error"}`
  counts pull-throughs,
  `mockly_registry_mirror_index_lookups_total{result="found|not_found|error|throttled"}`
  the upstream lookups, and `mockly_registry_publishes_total` has the
  `upstream_conflict` and `upstream_unavailable` results. See
  [Metrics](index.md#metrics).
- **Logs.** Each stored version logs `mirrored` with its digest and size.
- **Timeouts.** One upstream version-list lookup is given 10 seconds; one
  whole pull, 15 minutes. A client waiting on a first-time pull of a large
  pack needs a [proxy timeout](deployment.md#behind-a-tls-terminating-proxy-or-gateway)
  to match.
- Everything on [the registry page](index.md) — tokens, the single-replica
  rule, backups — applies to a mirror too.
