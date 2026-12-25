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
| `helm test` pod | requests `/readyz` through the Service |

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

From a git checkout the chart's `appVersion` is a placeholder, so name a
released image: `helm install packs helm/mockly-registry --set image.tag=0.18.0`.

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
`mockly`, namespace `mockly-prod`. Its values look like this; the Secrets come
from ExternalSecrets in homelab, and the Gateway listener, certificate,
PodMonitor and NetworkPolicy are platform-owned there:

```yaml
registry:
  logFormat: json
  trustProxy: true
  tokens:
    - name: mockly-ci
      sha256: <sha256 of the token>
      publish: ["mockly", "dever-*"]

httpRoute:
  enabled: true
  host: mockly-packs.dever.dk
  gateway:
    name: minas-tirith
    namespace: envoy-gateway-system
    sectionName: mockly-prod

deploymentAnnotations:
  reloader.stakater.com/auto: "true"

backup:
  enabled: true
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

**Memory.** An upload is read into memory and checked before it is stored. The
default limit (512Mi) covers a couple of 64 MiB publishes at once.

**Metrics.** Prometheus metrics are served on a second port (`metrics`, 9090)
that the Service does not expose, so a route never serves them. Scrape the pod,
for example with a PodMonitor selecting `app: <release name>`.

**Configuration changes restart the pod.** The pod carries a checksum of
`registry.yaml`. A change to the Secret in `envFromSecret` does not; restart the
Deployment or use a reloader (`deploymentAnnotations`).

## Backup and restore

`backup.enabled: true` adds a CronJob that pushes the storage directory to a
[restic](https://restic.net) repository. `backup.existingSecret` names a Secret
with `RESTIC_REPOSITORY` and `RESTIC_PASSWORD` (plus whatever the repository's
backend needs).

- It runs on the same node as the registry pod and mounts the volume read-only,
  because a `ReadWriteOnce` volume can't be mounted from two nodes. While the
  registry is scaled to zero the job stays pending.
- Snapshots are tagged `mockly-registry`, with `backup.host` as the host
  (default: the release name).
- It only adds snapshots. It never runs `restic forget` or `prune`, so it works
  against an append-only store; expire old snapshots where the store lives.

Restore, with the same repository and password:

```bash
helm upgrade <release> ... --set replicaCount=0        # stop the registry
# in a pod that mounts the claim <release>-data at /var/lib/mockly-registry:
restic restore latest --tag mockly-registry --target /
helm upgrade <release> ... --set replicaCount=1
```

restic restores the files to the path they were backed up from
(`/var/lib/mockly-registry/data`).

## Values

### Image and naming

| Value | Default | Description |
| --- | --- | --- |
| `nameOverride` | `""` | Overrides the chart name in the `app.kubernetes.io/name` label. |
| `fullnameOverride` | `""` | Name of every resource. Default: the release name. |
| `image.repository` | `ghcr.io/dever-labs/mockly` | The Mockly image. |
| `image.tag` | `""` | Plain semver without `v`. Empty: the chart's `appVersion`. |
| `image.digest` | `""` | Optional `sha256:...`; the image is then `repository:tag@digest`. |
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
| `registry.tokens` | `[]` | Accepted tokens: `name`, one of `sha256` / `env`, optional `publish` (namespace globs). |
| `registry.upstream.url` | `""` | Upstream registry to mirror. Empty: not a mirror. |
| `registry.upstream.tokenEnv` | `""` | Environment variable with a token for the upstream. |
| `registry.upstream.namespaces` | `[]` | Namespaces fetched from the upstream. Empty: all. |
| `registry.upstream.allowAnonymousProxy` | `false` | Let clients without a token pull through the mirror. |
| `registry.logFormat` | `text` | `text` or `json`. |
| `registry.logLevel` | `info` | `debug`, `info`, `warn` or `error`. |
| `registry.trustProxy` | `false` | Take the client address from forwarded headers. Only behind your own proxy. |
| `registry.shutdownGraceSeconds` | `20` | Time for running requests to finish on shutdown (`shutdown_grace`). |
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
| `probes.startup` | `/healthz`, every 2s, 30 failures | `path`, `periodSeconds`, `timeoutSeconds`, `failureThreshold`. |
| `probes.liveness` | `/healthz`, every 10s, 6 failures | Same fields. |
| `probes.readiness` | `/readyz`, every 5s, 3 failures | Same fields. Also what `helm test` requests. |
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
| `backup.existingSecret` | `""` | Secret with `RESTIC_REPOSITORY` and `RESTIC_PASSWORD`. Required when enabled. |
| `backup.host` | `""` | restic `--host`. Default: the release name. |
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
[kubeconform](https://github.com/yannh/kubeconform) when it is installed, checks
that the guards refuse what they should, and checks the release contract (with
`image.tag` unset the chart runs `ghcr.io/dever-labs/mockly:<appVersion>`). CI
runs the same script on every pull request.

`version` in `Chart.yaml` is bumped by release-please; `appVersion` is a
placeholder that the release pipeline overrides when it packages the chart.
