# CI Integration

Mockly is a single static binary with no runtime dependencies — ideal for CI.

## GitHub Actions

```yaml
steps:
  - uses: actions/checkout@v5

  - name: Start Mockly
    id: mockly
    uses: dever-labs/mockly/.github/actions/setup-mockly@v0.18.0 # x-release-please-version
    with:
      version: v0.18.0         # x-release-please-version
      config: mockly.yaml      # path to your config
      api-port: 9091           # management API port (default)
      ready-timeout: 30        # seconds to wait for the API to come up (default)

  - name: Run tests
    run: npm test

  - name: Upload mockly logs on failure
    if: failure()
    uses: actions/upload-artifact@v4
    with:
      name: mockly-logs
      path: ${{ steps.mockly.outputs.log-file }}
```

The action verifies the downloaded binary's checksum against the release's
`checksums.txt`, and automatically:
- Downloads the right binary for the runner OS/arch
- Starts mockly in the background, capturing its stdout/stderr to the file
  exposed as the `log-file` output
- Waits up to `ready-timeout` seconds (default 30) for the server to be ready
- Stops mockly via a genuine `post` step, which GitHub Actions guarantees to
  run after every later step in the job — including your test step — even if
  an earlier step failed. (This action runs as a `node20` JS action rather
  than a composite action specifically so this teardown step can be a true
  post-job hook; composite actions have no equivalent mechanism and would run
  all their steps inline, stopping mockly immediately instead of at the end
  of the job.)

---

## GitLab CI

Include the template and extend the `.mockly-start` job:

```yaml
include:
  - remote: 'https://raw.githubusercontent.com/dever-labs/mockly/main/.gitlab/mockly.yml'

integration-tests:
  extends: .mockly-start
  variables:
    MOCKLY_VERSION: "v0.18.0" # x-release-please-version
    MOCKLY_CONFIG: "mockly.yaml"
  script:
    - ./run-tests.sh
```

Or run it as a Docker service (no binary install needed):

```yaml
integration-tests:
  image: alpine:3.21
  services:
    - name: ghcr.io/dever-labs/mockly:latest
      alias: mockly
      variables:
        # mount config via CI artifacts or inline
  variables:
    MOCKLY_URL: http://mockly:9091
  script:
    - apk add --no-cache curl
    - curl "$MOCKLY_URL/api/protocols"
    - ./run-tests.sh
```

---

## Any CI (install script)

A new release is published a few minutes before its binaries are attached to
it. In that window "latest" (the default of the install scripts and of the
`setup-mockly` action's `version`) installs the newest release that has them,
and says so.

```sh
# Install latest release
curl -sSfL https://raw.githubusercontent.com/dever-labs/mockly/main/install.sh | bash

# Or pin to a version
export MOCKLY_VERSION=v0.18.0 # x-release-please-version
curl -sSfL https://raw.githubusercontent.com/dever-labs/mockly/main/install.sh | bash

# Or install from a mirror of the GitHub release assets (e.g. Artifactory);
# assets are fetched from $MOCKLY_DOWNLOAD_BASE_URL/<version>/<asset>. Pin the
# version: "latest" is resolved on GitHub. The URL must be https://
# (MOCKLY_ALLOW_INSECURE_DOWNLOAD=1 overrides that). checksums.txt comes from
# the mirror too, so the checksum check catches a corrupted download, not a
# mirror serving a different binary: trust the mirror as you would GitHub.
export MOCKLY_DOWNLOAD_BASE_URL=https://artifactory.example.com/artifactory/github-releases/dever-labs/mockly/releases/download
curl -sSfL https://raw.githubusercontent.com/dever-labs/mockly/main/install.sh | bash

# Start in background and wait for ready
mockly start -c mockly.yaml &
until curl -sf http://localhost:9091/api/protocols; do sleep 1; done
```

Windows (PowerShell):

```powershell
# Install latest release
irm https://raw.githubusercontent.com/dever-labs/mockly/main/install.ps1 | iex

# Or pin to a version
$env:MOCKLY_VERSION = "v0.18.0" # x-release-please-version
irm https://raw.githubusercontent.com/dever-labs/mockly/main/install.ps1 | iex

# From a mirror, as above (or -BaseUrl when running the script as a file)
$env:MOCKLY_DOWNLOAD_BASE_URL = "https://artifactory.example.com/artifactory/github-releases/dever-labs/mockly/releases/download"
irm https://raw.githubusercontent.com/dever-labs/mockly/main/install.ps1 | iex
```

Or via [Scoop](https://scoop.sh):

```powershell
scoop bucket add dever-labs https://github.com/dever-labs/scoop-bucket
scoop install mockly
```

---

## Linux packages (.deb/.rpm)

Every release publishes `.deb` and `.rpm` packages (amd64 and arm64) as release
assets, for fleets or Dockerfile/provisioning scripts managed through
`apt`/`yum` rather than a raw binary download. There's no hosted apt/yum
repository (yet) — download the asset for your release and architecture
directly:

```sh
# Debian/Ubuntu
curl -sSfL -o mockly.deb \
  https://github.com/dever-labs/mockly/releases/latest/download/mockly-linux-amd64.deb
sudo apt install ./mockly.deb

# RHEL/Fedora/CentOS
curl -sSfL -o mockly.rpm \
  https://github.com/dever-labs/mockly/releases/latest/download/mockly-linux-amd64.rpm
sudo yum install ./mockly.rpm
```

Both packages install the `mockly` binary to `/usr/bin/mockly`, so it's
immediately on `PATH`.

---

## Homebrew (macOS/Linux)

```sh
brew install dever-labs/tap/mockly
```

Published via the [`dever-labs/homebrew-tap`](https://github.com/dever-labs/homebrew-tap)
repository, updated automatically by goreleaser on every release (darwin/linux,
amd64/arm64).

---

## npm / npx

```sh
npx @dever-labs/mockly-cli start --config mockly.yaml
```

Downloads the matching platform binary on first run (no separate install
step) via [`@dever-labs/mockly-cli`](https://www.npmjs.com/package/@dever-labs/mockly-cli) —
useful in JS/TS-only CI pipelines that already have Node.js available and
would rather not shell out to curl/Docker/apt. Supports the same
`MOCKLY_DOWNLOAD_BASE_URL`/`MOCKLY_BINARY_PATH`/proxy environment variables
as [`@dever-labs/mockly-driver`](clients/node.md).

---

## Docker

```sh
# Run with your local config
docker run --rm \
  -v "$PWD/mockly.yaml:/config/mockly.yaml:ro" \
  -p 8080:8080 -p 9091:9091 \
  ghcr.io/dever-labs/mockly:latest

# Or with docker compose
docker compose up
```

---

## Mock packs in CI

If your config declares [`packs:`](packs/using-packs.md), commit `mockly.lock`
and start Mockly in strict mode:

```sh
mockly start -c mockly.yaml --frozen-lockfile &
```

`--frozen-lockfile` fails when `mockly.lock` is missing, empty, truncated (it
must end with its `end: true` line) or out of sync with `packs:`, never
resolves a newer version, and verifies every pack, cached ones included,
against the digests pinned in the lock. A pack's `allow:` is not part of the
lock and is not checked. `mockly config validate --frozen-lockfile` makes the
same checks without downloading anything. On its own it is
not an offline mode: packs missing from the runner's cache are downloaded, so
the job needs network access to the registry — and, for a registry that
requires one, a token in `MOCKLY_REGISTRY_TOKEN_<HOST>`. Add `--offline`
(`mockly start --frozen-lockfile --offline`) for a run that is guaranteed not
to touch the network: it fails, naming the pack, if anything is not already
in the restored cache. See [`--offline`](packs/using-packs.md#-offline).

```yaml
env:
  # for packs on mockly-registry.acme.internal
  MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL: ${{ secrets.MOCKLY_REGISTRY_TOKEN }}
  # optional: a directory your CI caches between runs, keyed on mockly.lock
  MOCKLY_CACHE_DIR: ${{ runner.temp }}/mockly-cache
```

With the Docker image, mount the lockfile next to the config. The image's
home directory is `/config`, so the pack cache lands in `/config/.cache/mockly`
and is lost with the container unless you point `MOCKLY_CACHE_DIR` at a
volume:

```sh
# Once: a cache volume the image's user (uid 65532) can write to
docker run --rm --user 0 -v mockly-cache:/cache --entrypoint chown \
  ghcr.io/dever-labs/mockly:latest 65532:65532 /cache

docker run --rm \
  -v "$PWD/mockly.yaml:/config/mockly.yaml:ro" \
  -v "$PWD/mockly.lock:/config/mockly.lock:ro" \
  -v mockly-cache:/cache -e MOCKLY_CACHE_DIR=/cache \
  -e MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL \
  -p 8080:8080 -p 9091:9091 \
  ghcr.io/dever-labs/mockly:latest \
  start -c /config/mockly.yaml --frozen-lockfile
```

See [Using packs in CI](packs/using-packs.md#using-packs-in-ci) for the token
naming rule, read-only mounts and what `--frozen-lockfile` does and does not
guarantee.
