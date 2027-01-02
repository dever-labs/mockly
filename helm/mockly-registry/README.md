# mockly-registry

Helm chart for Mockly's pack registry server, `mockly registry serve`: the
`/v1` HTTP API that `mockly fetch`, `mockly update` and `mockly publish` talk to.

It deploys one thing, the registry, from the ordinary Mockly image
(`ghcr.io/dever-labs/mockly`) started with `registry serve --config
/etc/mockly-registry/registry.yaml`. It does not deploy a Mockly mock server.

What you get:

| Resource | Notes |
| --- | --- |
| Deployment | one pod, `Recreate` strategy, Pod Security "restricted" |
| ConfigMap | `registry.yaml`, generated from the `registry` values |
| Service | the API port only |
| PersistentVolumeClaim | the packs; `ReadWriteOnce`, kept on uninstall by default |
| ServiceAccount | no token mounted |
| HTTPRoute | optional (`httpRoute.enabled`) |
| CronJob | optional restic backup (`backup.enabled`) |
| `helm test` pod | requests `/readyz` through the Service; passes on a 200 (reads work) |

The chart never creates a Namespace, NetworkPolicy, ResourceQuota, LimitRange,
Certificate, Gateway, Secret or anything cluster-scoped. Those belong to whoever
runs the cluster.

## Install

Released charts are published to `oci://ghcr.io/dever-labs/charts`. A chart's
version is the Mockly release it runs, so `--version 0.18.0` runs
`ghcr.io/dever-labs/mockly:0.18.0`.

```bash
helm install packs oci://ghcr.io/dever-labs/charts/mockly-registry \
  --version <mockly version> \
  --namespace mockly-registry --create-namespace
```

That is a registry anyone in the cluster can read and nobody can publish to. Look
at it:

```bash
helm test packs -n mockly-registry
kubectl -n mockly-registry port-forward svc/packs 5000:5000
curl http://localhost:5000/readyz
```

`/readyz` answers JSON, for example
`{"status":"ready","storage":{"readable":true,"writable":true,"accepting_publishes":true,...}}`.
Its status code says whether reads work: `200` while the storage directory can
be read, `503` (`"status":"unavailable"`) when it can't. A full or read-only
volume is `200` with `"status":"degraded"`: publishes are refused, every pack can
still be fetched, so the pod stays in the Service.

From a git checkout the chart's `appVersion` is a placeholder (`0.0.0`), not a
released image, and the chart refuses to render until you name one:
`helm install packs helm/mockly-registry --set image.tag=0.18.0` (or
`image.digest`).

### Let someone publish

Tokens are never written into values in plain text. Either give the sha256 of
the token (not a secret, lives in the ConfigMap), or name an environment
variable and supply it from a Secret you manage.

```bash
mockly registry token        # prints a new token and its sha256
```

```yaml
# values.yaml
registry:
  tokens:
    - name: ci
      sha256: <the sha256 printed above>
      publish: ["acme-*"]          # namespaces it may publish to
    - name: release-bot
      env: REGISTRY_TOKEN_RELEASE_BOT
      publish: ["*"]
envFromSecret: registry-tokens     # a Secret with key REGISTRY_TOKEN_RELEASE_BOT
```

A token without `publish` can only read, which matters once `registry.private`
is `true` (then every read needs a token too).

### Expose it

With the Gateway API, attach a route to a Gateway and listener that already
exist, with TLS terminated there:

```yaml
registry:
  trustProxy: true                 # only behind a proxy you control
httpRoute:
  enabled: true
  host: packs.example.com
  gateway:
    name: public
    namespace: gateway-system
    sectionName: packs             # optional
```

The route gets a 300s request timeout (`httpRoute.requestTimeout`): a pack may
be 64 MiB, and Envoy Gateway's default of 15s cuts a slow upload off.

### Mirror another registry

```yaml
registry:
  private: true
  tokens:
    - name: developers
      env: MIRROR_READ_TOKEN
  upstream:
    url: https://mockly-packs.dever.dk
    tokenEnv: UPSTREAM_TOKEN       # optional
envFromSecret: mirror-tokens
```

### dever-labs homelab (Minas Tirith)

The registry at `mockly-packs.dever.dk` is this chart, released by Flux from
`dever-labs/homelab` (`workloads/minas-tirith/prod/mockly/`). Release name
`mockly`, namespace `mockly-prod`. Its values look like this; the backup Secret
comes from an ExternalSecret in homelab, and the Gateway listener, certificate,
PodMonitor and NetworkPolicy are platform-owned there:

```yaml
registry:
  logFormat: json
  trustProxy: true
  tokens:
    - name: mockly-ci
      sha256: <sha256 of the token>
      publish: ["mockly"]

persistence:
  size: 10Gi
  storageClass: hcloud-volumes-retain

httpRoute:
  enabled: true
  host: mockly-packs.dever.dk
  gateway:
    name: minas-tirith
    namespace: envoy-gateway-system
    sectionName: mockly-prod

backup:
  enabled: true
  schedule: "7 2 * * *"
  existingSecret: offsite-backup   # RESTIC_REPOSITORY, RESTIC_PASSWORD
  host: minas-tirith
```

The image tag is not in those values: the HelmRelease pins the chart version and
`image.tag` on two lines that the release pipeline (`deploy.yml`) rewrites in a
pull request.

## Things to know

**One replica.** The registry takes an exclusive lock on its storage directory,
and the volume is `ReadWriteOnce`. The chart refuses `replicaCount` above 1, has
no autoscaler, and replaces the pod (`Recreate`) instead of rolling it, so an
upgrade is a few seconds of downtime. `replicaCount: 0` stops the registry and
keeps the volume, for a restore.

**The volume outlives the release.** With `persistence.keep: true` (the default)
`helm uninstall` leaves the claim `<release>-data` in place. Reinstalling under
the same release name picks it up again. Delete it yourself when you mean it.

**Memory.** An upload is streamed to a file under the storage directory
(`_staging`) and checked from there, so a publish does not cost its size in
memory, and at most `registry.limits.maxConcurrentUploads` (8) run at once. The
chart also sets `GOMEMLIMIT` to 90% of the memory limit (`goMemLimit`): a soft
limit that makes Go's garbage collector work harder as the heap nears it, before
the kernel OOM-kills the container. It does not cap memory, so raise
`resources.limits.memory` if the pod is OOM-killed.

**Limits.** `registry.limits` writes the server's limit settings into
`registry.yaml`, with the server's own defaults: 1024 connections, 8 uploads at
once (2 per token), 10 minutes per upload, 16 KiB/s minimum transfer rate, and
256 MiB of free space kept on the volume. A publish that would go below that,
or over `maxStorageBytes` / `maxNamespaceBytes` (no cap by default), is refused
with `507`; one over `maxVersionsPerPack`, or a pack's 10,001st version, with
`400`. `httpRoute.requestTimeout` (300s) ends a request on the route before
`maxUploadDuration` does.

**Probes and metrics.** The registry serves Prometheus metrics, `/healthz` and
`/readyz` on a second port (`metrics`, 9090) that the Service does not expose,
so a route never serves them. The startup, liveness and readiness probes use
that port: it is not subject to `maxConnections`, so a flood of clients can't
get a healthy pod restarted. Scrape the pod, for example with a PodMonitor
selecting `app: <release name>`. Alert on `mockly_registry_storage_readable == 0`
(reads fail; `/readyz` is 503) and on `mockly_registry_storage_ready == 0`
(publishes are refused: the volume is full, read-only or unreadable).

**Configuration changes restart the pod.** The pod carries a checksum of
`registry.yaml`. A change to the Secret in `envFromSecret` does not; restart the
Deployment or use a reloader (`deploymentAnnotations`).

## Backup and restore

`backup.enabled: true` adds a CronJob that pushes the storage directory to a
[restic](https://restic.net) repository. `backup.existingSecret` names a Secret
with `RESTIC_REPOSITORY` and `RESTIC_PASSWORD` (plus whatever the repository's
backend needs).

- It runs on the same node as the registry pod and mounts the volume read-only,
  because a `ReadWriteOnce` volume can't be mounted from two nodes.
- A run that cannot start does not block the next one. While the registry is
  scaled to zero, or until the Secret exists, the job's pod is Pending; the job
  is ended after `backup.activeDeadlineSeconds` (default one hour) and counted
  as failed, and a run that could not be created within
  `backup.startingDeadlineSeconds` of its time is skipped.
- Snapshots are tagged `mockly-registry`, with `backup.host` as the host
  (default: the release name).
- It only adds snapshots. It never runs `restic forget` or `prune`, so it works
  against an append-only store; expire old snapshots where the store lives.
- The repository is created on the first run, and only when restic reports that
  there is none (`restic cat config` exits 10). Any other error — a wrong
  password, an unreachable store — fails the run with restic's own message.
- restic's cache is an `emptyDir` (`/cache`), gone with the pod.

**What is left out.** The copy is taken while the registry runs, so the server's
working files are excluded. None of them is part of a pack:

| Excluded | What it is |
| --- | --- |
| `<storage>/_staging` | Uploads in flight. Entries are renamed away while restic reads them. |
| `<storage>/.registry.lock` | The server's lock on the directory. |
| `.*.tmp-*`, `.tmp-*` (any depth) | A version or index being written (`.2.0.0.tmp-123`, `.index.json.tmp-123`), renamed into place when complete. |
| `.write-probe*` (any depth) | The storage check's probe file (`.write-probe`; releases before it named it `.write-probe-<random>`). |

`backup.extraExcludes` adds patterns of your own.

**Unreadable files.** restic exits 3 when it saved a snapshot but could not read
some files. By default that fails the run (`backup.failOnUnreadableFiles: true`),
so it is retried and noticed. Set it to `false` to accept such a snapshot with a
warning in the job's log.

### Restore

A restore has to leave the directory holding **exactly** what the snapshot
holds. Files that are newer than the snapshot — a pack published after it, a
half-written upload — must not survive next to the restored index, so either
restore into an empty directory or let restic delete what the snapshot doesn't
have.

Stop the registry, then work in a pod that mounts the claim `<release>-data` at
`/var/lib/mockly-registry`, runs as user `65532`, and has `RESTIC_REPOSITORY` and
`RESTIC_PASSWORD` set (the restic image the backup uses will do). `<host>` is
`backup.host`, by default the release name.

```bash
helm upgrade <release> ... --set replicaCount=0        # stop the registry

# Which snapshot? `latest` below can be replaced by a snapshot id from this list.
restic snapshots --tag mockly-registry --host <host>
```

Either into an emptied directory:

```bash
find /var/lib/mockly-registry/data -mindepth 1 -delete
restic restore latest --tag mockly-registry --host <host> --target /
```

or in place, deleting whatever the snapshot does not contain (look first):

```bash
restic restore latest:/var/lib/mockly-registry/data --tag mockly-registry --host <host> \
  --target /var/lib/mockly-registry/data --delete --dry-run -vv
restic restore latest:/var/lib/mockly-registry/data --tag mockly-registry --host <host> \
  --target /var/lib/mockly-registry/data --delete
```

Then start it again:

```bash
helm upgrade <release> ... --set replicaCount=1
```

The first form restores the files to the path they were backed up from
(`/var/lib/mockly-registry/data`, or `persistence.mountPath`/`subDirectory` if
you changed them). In the second form `--delete` is only safe because both the
snapshot path and the target name the storage directory: with `--target /` it
would apply to the whole filesystem. The server recreates `_staging` and its
lock when it starts.

## Values

### Image and naming

| Value | Default | Description |
| --- | --- | --- |
| `nameOverride` | `""` | Overrides the chart name in the `app.kubernetes.io/name` label. |
| `fullnameOverride` | `""` | Name of every resource. Default: the release name. |
| `image.repository` | `ghcr.io/dever-labs/mockly` | The Mockly image. |
| `image.tag` | `""` | Plain semver without `v`. Empty: the chart's `appVersion`. A chart from a git checkout (appVersion `0.0.0`) needs this or `image.digest`. |
| `image.digest` | `""` | Optional `sha256:...`; the image is then `repository:tag@digest` (`repository@digest` when there is no tag). |
| `image.pullPolicy` | `IfNotPresent` | |
| `imagePullSecrets` | `[]` | Pull secrets for the registry, backup and test pods. |
| `replicaCount` | `1` | `0` or `1`. More is refused. |

### Registry (`registry.yaml`)

| Value | Default | Description |
| --- | --- | --- |
| `registry.args` | `[registry, serve]` | Arguments before `--config <file>`. |
| `registry.port` | `5000` | API port (`listen`); container port `http`. |
| `registry.metricsPort` | `9090` | Metrics port (`metrics_listen`); container port `metrics`, not on the Service. |
| `registry.private` | `false` | `true`: reads and search need a token too. |
| `registry.tokens` | `[]` | Accepted tokens: `name`, one of `sha256` / `env`, optional `publish` (namespace globs), `read` (namespace globs a token may read on a private registry; omitted: all), `expires` (RFC 3339) and `admin`. |
| `registry.tokensFile.enabled` | `false` | Render the tokens into their own ConfigMap (`<release>-tokens`), mounted as a directory and read through `tokens_file`. It is not part of `checksum/config`: changing tokens doesn't restart the pod, the server reloads them (allow ~60-90s for the kubelet to update the mount, plus up to 30s). `env` tokens' secrets still need a restart. |
| `registry.upstream.url` | `""` | Upstream registry to mirror. Empty: not a mirror. |
| `registry.upstream.tokenEnv` | `""` | Environment variable with a token for the upstream. |
| `registry.upstream.namespaces` | `[]` | Namespaces fetched from the upstream. Empty: all. |
| `registry.upstream.honorRemovals` | unset (server default `true`) | `honor_removals`: when the upstream removes a version, delete the mirror's copy and answer 410. `false` keeps serving copies pulled before the removal. |
| `registry.upstream.allowAnonymousProxy` | `false` | Acknowledge that, with `tokenEnv` set and `private` false, anyone who can reach the registry reads everything the upstream token can (`allow_anonymous_proxy`). Without it the server refuses that combination at startup. No effect otherwise. |
| `registry.upstream.indexTTL` | `1m` | How long an upstream index answer is reused (`index_ttl`). |
| `registry.upstream.maxLookupsPerSecond` | `20` | Lookups of unknown names per second (`max_lookups_per_second`); over it, `429`. Negative: no limit. |
| `registry.upstream.maxConcurrentLookups` | `8` | Upstream index requests at once (`max_concurrent_lookups`). Negative: no limit. |
| `registry.logFormat` | `text` | `text` or `json`. |
| `registry.logLevel` | `info` | `debug`, `info`, `warn` or `error`. |
| `registry.trustProxy` | `false` | The access log's `remote` is the last `X-Forwarded-For` entry instead of the peer address (`trust_proxy`). Affects only the log. Only behind your own proxy. |
| `registry.limits.maxConnections` | `1024` | Connections open at once on the API port (`max_connections`). Negative: no limit. |
| `registry.limits.maxConcurrentUploads` | `8` | Publishes in progress at once (`max_concurrent_uploads`); over it, `429`. Negative: no limit. |
| `registry.limits.maxConcurrentUploadsPerToken` | `2` | The same for one token (`max_concurrent_uploads_per_token`). Written to `registry.yaml` only when it is not `2`: Trivy's KSV-0109 reports a ConfigMap line ending in `_token: <value>` as a stored secret. |
| `registry.limits.maxUploadDuration` | `10m` | Longest one upload may take (`max_upload_duration`). A Go duration with a unit; `-1s`: no limit (a bare `-1` is refused). |
| `registry.limits.minTransferRate` | `16Ki` | Slowest transfer allowed, bytes per second (`min_transfer_rate`). Negative: off. |
| `registry.limits.minFreeBytes` | `256Mi` | Free space kept on the volume (`min_free_bytes`); below it publishes get `507`. Negative: off. |
| `registry.limits.maxStorageBytes` | `0` | Cap on all stored tarballs (`max_storage_bytes`); over it, `507`. `0`: no cap. |
| `registry.limits.maxNamespaceBytes` | `0` | Cap on one namespace's tarballs (`max_namespace_bytes`); over it, `507`. `0`: no cap. |
| `registry.limits.maxVersionsPerPack` | `0` | Versions per pack (`max_versions_per_pack`); over it, `400`. `0`: only the index's 10,000. |
| `registry.shutdownGraceSeconds` | `20` | Time downloads in progress get to finish on shutdown (`shutdown_grace`); at least `1`. Uploads still being received are cut off at once with `503` and retried by the client. |
| `registry.extraConfig` | `{}` | Extra keys merged over the generated `registry.yaml`. Unknown keys stop the server. |
| `envFromSecret` | `""` | Existing Secret whose keys become environment variables (the `env` tokens). |
| `extraEnv` | `[]` | Extra environment variables for the registry container. |

### Storage

| Value | Default | Description |
| --- | --- | --- |
| `persistence.enabled` | `true` | `false`: an `emptyDir`; packs are lost with the pod. |
| `persistence.existingClaim` | `""` | Use this claim instead of creating `<release>-data`. |
| `persistence.storageClass` | `""` | Empty: the default class. `-`: no class. |
| `persistence.size` | `10Gi` | Size of the claim. |
| `persistence.keep` | `true` | Keep the claim on uninstall (`helm.sh/resource-policy: keep`). |
| `persistence.annotations` | `{}` | Extra annotations for the claim. |
| `persistence.mountPath` | `/var/lib/mockly-registry` | Where the volume is mounted. |
| `persistence.subDirectory` | `data` | Directory below `mountPath` that holds the packs (`storage`) and is backed up. Empty: the mount point itself. |

### Network

| Value | Default | Description |
| --- | --- | --- |
| `service.type` | `ClusterIP` | |
| `service.port` | `5000` | Service port for the API. |
| `service.annotations` | `{}` | |
| `httpRoute.enabled` | `false` | Create a Gateway API `HTTPRoute`. |
| `httpRoute.host` | `""` | Hostname of the route. Required when enabled. |
| `httpRoute.gateway.name` | `""` | Gateway to attach to. Required when enabled. |
| `httpRoute.gateway.namespace` | `""` | Its namespace. Empty: the release's. |
| `httpRoute.gateway.sectionName` | `""` | Listener on the Gateway. Empty: any that accepts the route. |
| `httpRoute.requestTimeout` | `300s` | Request timeout on the route. Empty: the gateway's default. |
| `httpRoute.annotations` | `{}` | |

### Pod

| Value | Default | Description |
| --- | --- | --- |
| `serviceAccount.create` | `true` | Create a ServiceAccount (no token is mounted either way). |
| `serviceAccount.name` | `""` | Default: the release name, or `default` when not created. |
| `serviceAccount.annotations` | `{}` | |
| `podSecurityContext` | restricted, user/group/fsGroup `65532` | Pod security context. |
| `containerSecurityContext` | no privilege escalation, read-only root, all capabilities dropped | Container security context. |
| `resources` | requests `50m` / `128Mi`, limit `512Mi` memory | No CPU limit. |
| `goMemLimit.enabled` | `true` | Set `GOMEMLIMIT` on the registry from `resources.limits.memory`. Nothing is set without a memory limit, or when `extraEnv` sets `GOMEMLIMIT`. |
| `goMemLimit.percent` | `90` | Share of the memory limit, 1-100. Computed in bytes for limits written as a plain number or with `k`, `M`, `G`, `T`, `Ki`, `Mi`, `Gi`, `Ti`; for any other notation the limit itself is passed through the downward API (100%). |
| `probes.startup` | `/healthz`, every 2s, 30 failures | `path`, `periodSeconds`, `timeoutSeconds`, `failureThreshold`. All probes use the `metrics` port. |
| `probes.liveness` | `/healthz`, every 10s, 6 failures | Same fields. |
| `probes.readiness` | `/readyz`, every 5s, 3 failures | Same fields. Ready while reads work (`200`); a full or read-only volume stays ready. Also what `helm test` requests. |
| `terminationGracePeriodSeconds` | empty | Empty: `registry.shutdownGraceSeconds` + 10. Must be greater than it. |
| `deploymentAnnotations` | `{}` | Annotations on the Deployment. |
| `podAnnotations` | `{}` | Annotations on the registry pod. |
| `podLabels` | `{}` | Extra labels on the registry pod (it always has `app: <release>`). |
| `priorityClassName` | `""` | |
| `nodeSelector` | `{}` | |
| `tolerations` | `[]` | Also applied to the backup job. |
| `affinity` | `{}` | |
| `extraVolumes` | `[]` | Extra volumes for the registry pod. |
| `extraVolumeMounts` | `[]` | Extra mounts for the registry container. |

### Backup

| Value | Default | Description |
| --- | --- | --- |
| `backup.enabled` | `false` | Create the restic CronJob. Needs `persistence.enabled`. |
| `backup.schedule` | `17 3 * * *` | Cron schedule. |
| `backup.timeZone` | `""` | IANA time zone of the schedule. Empty: the cluster's. |
| `backup.startingDeadlineSeconds` | `3600` | A run not started within this of its scheduled time is skipped. |
| `backup.activeDeadlineSeconds` | `3600` | A run is ended and counted as failed after this long, Pending or running, so it can't block later runs. |
| `backup.existingSecret` | `""` | Secret with `RESTIC_REPOSITORY` and `RESTIC_PASSWORD`. Required when enabled. |
| `backup.host` | `""` | restic `--host`. Default: the release name. |
| `backup.extraExcludes` | `[]` | Extra restic `--exclude` patterns, after the built-in ones. No single quotes or line breaks. |
| `backup.failOnUnreadableFiles` | `true` | Fail the run when restic exits 3 (snapshot saved, some files unreadable). `false`: succeed with a warning. |
| `backup.cacheSizeLimit` | `""` | Size limit of the cache `emptyDir`. Empty: none. |
| `backup.image.repository` | `docker.io/restic/restic` | |
| `backup.image.tag` | `0.20.0` | |
| `backup.image.digest` | `sha256:93999df8…` | Pins the image. |
| `backup.resources` | requests `50m` / `64Mi`, limit `512Mi` memory | |
| `backup.podSecurityContext` | same as the registry's | The job reads files the registry wrote, so it runs as the same user. |
| `backup.containerSecurityContext` | same as the registry's | |

### Tests

| Value | Default | Description |
| --- | --- | --- |
| `tests.enabled` | `true` | Render the `helm test` pod. |
| `tests.image.repository` | `docker.io/curlimages/curl` | |
| `tests.image.tag` | `8.11.1` | |
| `tests.image.digest` | `sha256:c1fe1679…` | Pins the image. |
| `tests.resources` | requests `10m` / `16Mi`, limit `64Mi` memory | |

`values.schema.json` checks all of this at install time: a misspelled value, a
`logFormat` other than `text`/`json`, a token without a hash or variable, or a
second replica is refused before anything is applied.

## Developing the chart

```bash
make helm-check        # scripts/helm-check.sh
```

lints the chart with every file in `ci/`, validates the rendered manifests with
[kubeconform](https://github.com/yannh/kubeconform) when it is installed, loads
each rendered `registry.yaml` with the server's own config loader when Go is
installed, checks that the guards refuse what they should, and checks the
release contract (a
packaged chart with `image.tag` unset runs `ghcr.io/dever-labs/mockly:<appVersion>`,
and the chart as it is in git refuses to render without an image version). CI
runs the same script on every pull request and before a release is published.
`scripts/helm-kind-test.sh` (the `helm-kind.yml` workflow) installs the chart
with the `ci/` values files a bare cluster can run into a kind cluster, with the
release image built from the checkout, and runs `helm test`.
The values files in `ci/` name an `image.tag` for that reason.

`version` in `Chart.yaml` is bumped by release-please (the line marked
`# x-release-please-version`; keep the marker on it); `appVersion` is a
placeholder that the release pipeline overrides when it packages the chart.
