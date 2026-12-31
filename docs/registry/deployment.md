# Deploying a registry

How to run [`mockly registry serve`](index.md) for other people: behind a
reverse proxy, as a container, and on Kubernetes with the Helm chart.

Whatever the platform, three things hold:

- **One process per storage directory.** The registry locks its storage; a
  second replica refuses to start. Plan for a single instance and a few
  seconds of downtime on upgrade.
- **Clients need HTTPS and a hostname of its own.** See the next section.
- **State is one directory.** Mount a persistent volume at the storage path
  and [back it up](index.md#back-up-and-restore).

## Behind a TLS-terminating proxy or gateway

The usual setup: the registry listens on plain HTTP inside your network, and a
reverse proxy, ingress or gateway terminates TLS in front of it. (The registry
can also [serve HTTPS itself](configuration.md#tls).)

**It needs its own hostname — a path prefix does not work.** A pack reference
is `host/namespace/name:tag`, and clients always request
`https://<host>/v1/packs/…`. There is nowhere to put a prefix, so a registry
published at `https://tools.example.com/registry/` cannot be addressed. Give
it a name such as `mockly-registry.example.com` and route `/` to it.

**Clients require HTTPS.** `mockly` uses plain HTTP only for loopback hosts
(`localhost`, `127.0.0.0/8`, `::1`). Every other host is contacted over HTTPS
with normal certificate verification, and there is no flag to turn either off.
For a private CA, the standard `SSL_CERT_FILE` / `SSL_CERT_DIR` environment
variables apply on the client.

**Allow 64 MiB request bodies.** A pack upload is one `PUT` of up to 64 MiB.
Many proxies default to far less (nginx: 1 MiB) and answer `413` themselves.

**Allow long requests.** An upload may take up to
[`max_upload_duration`](configuration.md#limits) (default 10 minutes), and is
cut off earlier if it delivers no byte for 60 seconds or runs slower than
`min_transfer_rate` (default 16 KiB/s, averaged over 30 seconds of waiting). A
download is held to the same idle and rate rules but has no total limit. A
proxy with a short request timeout (Envoy Gateway's default is 15 seconds)
cuts slow uploads off first; the Helm chart sets 300 seconds on its route. On
a [mirror](mirror.md), the first request for a version also waits while the
mirror pulls it from the upstream.

**`Expect: 100-continue`.** `mockly publish` sends this header so that the
registry can refuse a publish (401, 403, 413, 429, 503, 507, and on a mirror
the upstream's names with 409) before the tarball is uploaded. The proxy must not reject it. A proxy that passes it through keeps
the early refusal; one that answers `100 Continue` itself, or ignores the
header (the client then starts sending after one second), still works — a
refused publish is just rejected after the upload instead of before it.

**Client addresses.** Behind a proxy, the access log's `remote` field is the
proxy's address unless you set [`trust_proxy: true`](index.md#logging), which
takes the last `X-Forwarded-For` entry instead. The proxy must *append* the
client address to that header (most do).

**Keep `/metrics` internal.** `/metrics` is unauthenticated and not served at
all by default. Set [`metrics_listen`](configuration.md) to a second port that
the proxy does not route (`":9090"`); the main port keeps answering `404` for
`/metrics`.

**Health checks.** Use `GET /healthz` for liveness and `GET /readyz` for
readiness, preferably on the `metrics_listen` port, which serves both and is
not subject to `max_connections`. `/readyz` is `200` while reads work — also
on a full or read-only volume, when its JSON body says `"status": "degraded"`
and publishes are refused — and `503` when the storage can't be read. See
[Readiness](index.md#readiness).

**Caching.** The registry sets `Cache-Control` itself: `no-cache` on
`index.json`, and `public, max-age=31536000, immutable` on version files
(`private, …` on a private registry). A caching proxy can honour those as they
are.

### nginx example

A configuration this was tested with — nginx terminating TLS for
`packs.example.com` in front of a registry at `registry:5000`:

```nginx
server {
    listen 443 ssl;
    server_name packs.example.com;

    ssl_certificate     /etc/nginx/tls/tls.crt;
    ssl_certificate_key /etc/nginx/tls/tls.key;

    # A pack may be 64 MiB; nginx's default limit is 1 MiB.
    client_max_body_size 64m;

    location / {
        proxy_pass http://registry:5000;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;

        # Uploads and (on a mirror) first-time pulls can take minutes.
        proxy_read_timeout 300s;
        proxy_send_timeout 300s;
        # Stream uploads to the registry instead of spooling them to disk first.
        proxy_request_buffering off;
        proxy_http_version 1.1;
    }
}
```

with the registry configured as:

```yaml
listen: ":5000"
storage: /var/lib/mockly-registry
log_format: json
trust_proxy: true
metrics_listen: ":9090"
tokens:
  - name: ci
    env: REGISTRY_TOKEN
    publish: ["payments-team"]
```

## Container image

The registry is the ordinary Mockly image, `ghcr.io/dever-labs/mockly`,
started with different arguments. There is no separate registry image.

| | |
|---|---|
| Entrypoint | `mockly` |
| Default command | `start` — a **mock server** (it picks up `/config/mockly.yaml` if one is mounted). Override it with `registry serve …`. |
| User | `65532:65532` (numeric, non-root) |
| Registry port | `5000` |
| Storage path | `/var/lib/mockly-registry` exists in the image, owned by `65532`. Mount a volume over it. |
| Platform | `linux/amd64` |
| Tags | `X.Y.Z`, `vX.Y.Z` and `latest`, per release |

`mockly registry` was added after v0.17.0; use an image from a release that
includes it.

```sh
docker run -d --name mockly-registry \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  -p 127.0.0.1:5000:5000 \
  -v mockly-registry:/var/lib/mockly-registry \
  -e REGISTRY_TOKEN="$REGISTRY_TOKEN" \
  ghcr.io/dever-labs/mockly:<version> \
  registry serve --storage /var/lib/mockly-registry --token-env REGISTRY_TOKEN --log-format json
```

```json
{"time":"2026-12-25T01:37:33.873515629Z","level":"INFO","msg":"--token-env: accepting the token held in this environment variable for publishing to every namespace; it is named after the variable in logs and whoami","env":"REGISTRY_TOKEN","token":"REGISTRY_TOKEN","publish":"*"}
{"time":"2026-12-25T01:37:33.876348254Z","level":"INFO","msg":"registry listening","addr":"[::]:5000","metrics_addr":"","metrics":"","storage":"/var/lib/mockly-registry","mirror_of":"","private":false,"tls":false,"tokens":1,"max_connections":1024,"max_concurrent_uploads":8}
```

What that command relies on:

- **The arguments replace the default command.** Everything after the image
  name is passed to `mockly`.
- **A read-only root filesystem works**, because the registry writes only
  under its storage directory — uploads in progress (streamed to `_staging/`,
  never held in memory) and its lock file included. It needs no writable
  `/tmp`.
- **The volume must be writable by uid 65532.** A named Docker volume mounted
  over `/var/lib/mockly-registry` inherits the image's ownership. A host
  directory (bind mount) must be `chown`ed to `65532` first; on Kubernetes use
  `fsGroup: 65532`. A volume the server may not write (wrong owner, so
  `permission denied`) is a setup mistake, and the server exits at startup:

    ```
    Error: registry: storage /var/lib/mockly-registry is not writable: open /var/lib/mockly-registry/.registry.lock: permission denied
    ```

    Storage that is read-only (no volume mounted over a read-only root, or
    a volume mounted read-only) or full is treated as an outage of
    publishing, not of fetching. The server starts, serves reads, refuses
    every publish with a 503, and logs at error level:

    ```
    level=ERROR msg="storage can't be written: serving reads only, every publish will be refused" storage=/var/lib/mockly-registry while="taking the storage lock" err="open /var/lib/mockly-registry/.registry.lock: read-only file system"
    ```

    On a full volume, `while` is `"preparing it"` and `err` ends in
    `no space left on device`. `/readyz` stays 200 with `"status":"degraded"`
    and `"accepting_publishes":false`, and the `mockly_registry_storage_writable` gauge is 0.

    The server decides this once, at startup: making the storage writable
    again (remounting the volume read-write, freeing space) does not bring
    publishing back by itself. **Restart the server** once the storage is
    writable; it then takes the storage lock and accepts publishes again.

- **No capabilities are needed**; the port is above 1024.
- The port is published on `127.0.0.1` here because clients only speak plain
  HTTP to loopback. For anything else, put a
  [TLS proxy](#behind-a-tls-terminating-proxy-or-gateway) in front.

For more than one token, or any setting without a flag, mount a
[`registry.yaml`](configuration.md) read-only and pass `--config`:

```sh
docker run -d --name mockly-registry \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  -v "$PWD/registry.yaml:/etc/mockly-registry/registry.yaml:ro" \
  -v mockly-registry:/var/lib/mockly-registry \
  -e MOCKLY_REGISTRY_CI_TOKEN="$CI_TOKEN" \
  ghcr.io/dever-labs/mockly:<version> \
  registry serve --config /etc/mockly-registry/registry.yaml
```

`docker stop` sends `SIGTERM`; the registry cuts off uploads still arriving
(the client retries), gives downloads `shutdown_grace` to finish, and exits 0.
Docker's own default stop timeout is 10 seconds, so pass `docker stop -t 40`
to let a 30-second grace period run out.

## Kubernetes: the Helm chart

The `mockly-registry` chart deploys exactly this: one Deployment running
`registry serve`, a ConfigMap with the generated `registry.yaml`, a Service, a
PersistentVolumeClaim, and optionally a Gateway API `HTTPRoute` and a backup
CronJob.

Released charts are published as OCI artifacts. A chart's version is the
Mockly release it runs, so `--version 0.18.0` runs
`ghcr.io/dever-labs/mockly:0.18.0`.

```sh
helm install packs oci://ghcr.io/dever-labs/charts/mockly-registry \
  --version <mockly version> \
  --namespace mockly-registry --create-namespace

helm test packs -n mockly-registry
```

With no values, that is a registry anyone in the cluster can read and nobody
can publish to. A more typical `values.yaml`:

```yaml
registry:
  logFormat: json
  trustProxy: true                    # only behind a proxy you control
  tokens:
    - name: ci
      sha256: <sha256 from `mockly registry token`>
      publish: ["payments-team", "acme-*"]
    - name: release-bot
      env: REGISTRY_TOKEN_RELEASE_BOT
      publish: ["*"]

envFromSecret: registry-tokens        # an existing Secret with key REGISTRY_TOKEN_RELEASE_BOT

persistence:
  size: 10Gi

httpRoute:
  enabled: true
  host: mockly-registry.example.com
  gateway:
    name: public
    namespace: gateway-system

backup:
  enabled: true
  existingSecret: registry-backup     # RESTIC_REPOSITORY, RESTIC_PASSWORD
```

The values that matter most:

| Value | Default | Why you would set it |
|---|---|---|
| `registry.tokens` | `[]` | Who may publish (and read, when private). Each entry has `name`, one of `sha256` / `env`, `publish`, and optionally `read`, `expires` and `admin` ([tokens](configuration.md#tokens)). |
| `registry.tokensFile.enabled` | `false` | Keep the tokens in a ConfigMap of their own, reloaded without a restart — [below](#rotating-tokens-without-a-restart). |
| `envFromSecret` | `""` | An existing Secret whose keys become environment variables — where `env` tokens come from. The chart never creates Secrets. |
| `registry.private` | `false` | Require a token for reads too. |
| `registry.upstream.url` | `""` | Run as a [mirror](mirror.md). |
| `registry.trustProxy` | `false` | Log real client addresses behind your gateway. |
| `persistence.size` / `storageClass` / `existingClaim` | `10Gi` / default class / — | Where the packs live. |
| `persistence.keep` | `true` | Keep the volume on `helm uninstall`. |
| `httpRoute.enabled`, `.host`, `.gateway.name` | `false` | Expose the registry through an existing Gateway, with TLS terminated there. |
| `httpRoute.requestTimeout` | `300s` | Request timeout on the route, sized for 64 MiB uploads. |
| `backup.enabled`, `.existingSecret` | `false` | The backup CronJob (below). |
| `image.tag` | chart `appVersion` | Run a different Mockly version than the chart's. Required (or `image.digest`) when installing the chart from a git checkout. |
| `registry.limits.*` | the server's defaults | The [limits](configuration.md#limits) in camelCase: `maxConnections` (1024), `maxConcurrentUploads` (8), `maxConcurrentUploadsPerToken` (2), `maxUploadDuration` (`10m`), `minTransferRate` (`16Ki`), `minFreeBytes` (`256Mi`), `maxStorageBytes`, `maxNamespaceBytes`, `maxVersionsPerPack` (all `0`, no cap). |
| `registry.upstream.indexTTL`, `.maxLookupsPerSecond`, `.maxConcurrentLookups` | `1m`, `20`, `8` | The mirror's [lookup settings](configuration.md#upstream). |
| `resources` | requests `50m` / `128Mi`, limit `512Mi` memory | Uploads are streamed to disk, not held in memory, so memory does not grow with pack size. |
| `goMemLimit.enabled`, `.percent` | `true`, `90` | Sets `GOMEMLIMIT` to that share of `resources.limits.memory`, so Go's garbage collector works harder before the container is OOM-killed. |
| `registry.extraConfig` | `{}` | Extra `registry.yaml` keys merged over the generated file. |

The complete list, with every default, is in the
[chart README](https://github.com/dever-labs/mockly/blob/main/helm/mockly-registry/README.md#values);
`values.schema.json` rejects misspelled or invalid values at install time.

The chart mirrors the `registry.yaml` fields under `registry.*` in camelCase
(`logFormat`, `trustProxy`, `upstream.tokenEnv`, `limits.minFreeBytes`, …),
serves metrics on a separate port (`registry.metricsPort`, 9090, rendered as
`metrics_listen: ":9090"`) that the Service does not expose, and points its
startup, liveness and readiness probes (`/healthz`, `/readyz`) at that port,
which is not subject to `max_connections`. A full or read-only volume keeps
the pod ready, since reads still work. `helm test` requests `/readyz` through
the Service and passes on a `200`. The chart runs with the "restricted" Pod
Security settings (uid/gid/fsGroup `65532`, read-only root filesystem, all
capabilities dropped), and creates no Namespace, Secret, Gateway, Certificate
or NetworkPolicy — those belong to whoever runs the cluster.

### Rotating tokens without a restart

By default the tokens are part of `registry.yaml`, whose hash is the pod's
`checksum/config` annotation, so changing `registry.tokens` rolls the pod —
and with `strategy: Recreate` (one pod owns the volume) that is a short outage
of reads too. With

```yaml
registry:
  tokensFile:
    enabled: true
```

the chart renders the tokens into a second ConfigMap, `<release>-tokens`, and
`registry.yaml` only names it (`tokens_file:
/etc/mockly-registry-tokens/access.yaml`). That ConfigMap is **not** part of
`checksum/config`, and it is mounted as a directory — no `subPath`, which the
kubelet would never update — so after a `helm upgrade` that only changes
tokens the pod keeps running and the server
[reloads](index.md#rotating-and-revoking) the new set by itself.

Expect a delay: the kubelet refreshes a mounted ConfigMap on its sync period
plus its cache TTL, typically **60–90 seconds**, and the server checks the file
every 30 seconds — so allow up to about two minutes between the upgrade and a
removed token being refused. Watch
`mockly_registry_config_last_reload_success_timestamp_seconds` (or the
`reloaded tokens` log line) to see it happen;
`mockly_registry_config_reloads_total{outcome="error"}` counts a set that
could not be used (the old one stays in force).

(The key is `access.yaml` rather than `tokens.yaml`: config scanners such as
Trivy, KSV-0109, report a ConfigMap key containing "token" as a stored secret.
It holds only hashes and variable names.) The tokens ConfigMap carries
`reloader.stakater.com/ignore: "true"`, so a
Stakater Reloader watching the Deployment (`deploymentAnnotations:
reloader.stakater.com/auto: "true"`) doesn't restart the pod for it. `env`
tokens still read their secret from `envFromSecret` at startup: rotating one of
those takes a restart, so prefer `sha256` tokens here.

### The single-replica constraint

The chart **refuses `replicaCount` above 1**, has no autoscaler, and uses the
`Recreate` strategy: on upgrade the old pod is stopped before the new one
starts, so there is a short outage instead of two processes on one volume.
The volume is `ReadWriteOnce`.

- `replicaCount: 0` stops the registry and keeps the volume — used for a
  restore.
- A config change restarts the pod (it carries a checksum of `registry.yaml`).
  A change to the Secret in `envFromSecret` does not; restart the Deployment
  or use a reloader via `deploymentAnnotations`.
- Keep `terminationGracePeriodSeconds` above `registry.shutdownGraceSeconds`
  (the chart defaults to the latter plus 10, and refuses a value that is not
  above it), so downloads in flight get the whole grace period on shutdown.

Clients that have their packs locked and cached do not notice the outage;
`mockly start` only contacts the registry for packs missing from the cache.

### Backup CronJob

`backup.enabled: true` adds a CronJob that pushes the storage directory to a
[restic](https://restic.net) repository. `backup.existingSecret` names a
Secret with `RESTIC_REPOSITORY` and `RESTIC_PASSWORD` (plus whatever the
repository's backend needs).

- It runs daily (`backup.schedule`, default `17 3 * * *`), on the same node as
  the registry pod, mounting the volume read-only — a `ReadWriteOnce` volume
  cannot be mounted from two nodes.
- While the registry is scaled to zero, or until the Secret exists, a run's pod
  is Pending. The run is ended after `backup.activeDeadlineSeconds` (default
  one hour) and counted as failed, so it never blocks the next one.
- The server's working files are left out: the `_staging` directory of uploads
  in flight, `.registry.lock`, and the temporary entries `.*.tmp-*`, `.tmp-*`
  and `.write-probe*`. `backup.extraExcludes` adds patterns.
- Snapshots are tagged `mockly-registry`, with `backup.host` as the restic
  host (default: the release name).
- It only adds snapshots; it never runs `restic forget` or `prune`. Expire old
  snapshots where the repository lives.
- The repository is created on the first run only when restic reports there is
  none; any other error (wrong password, unreachable store) fails the run.

Restore, with the same repository and password. The directory must end up
holding exactly what the snapshot holds, so restore into an emptied directory
(or use the in-place `--delete` form in the chart README):

```sh
helm upgrade <release> ... --set replicaCount=0        # stop the registry
# in a pod that mounts the claim <release>-data at /var/lib/mockly-registry:
find /var/lib/mockly-registry/data -mindepth 1 -delete
restic restore latest --tag mockly-registry --host <backup.host> --target /
helm upgrade <release> ... --set replicaCount=1
```

See [Back up and restore](index.md#back-up-and-restore) for what the storage
directory contains and why the restored bytes must be exact, and the
[chart README](https://github.com/dever-labs/mockly/blob/main/helm/mockly-registry/README.md#backup-and-restore)
for the details of the job.
