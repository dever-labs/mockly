#!/usr/bin/env bash
# Starts the release Docker image (Dockerfile.release, as goreleaser builds it)
# the way it is run, and checks it works (ci.yml, job "Build (goreleaser)"):
#
#   1. `mockly --version` prints <expected-version> (skipped without one: a
#      mockly from before --version existed)
#   2. `mockly start` (the image's default command) with a config in /config
#      serves an HTTP mock on 8080 and /api/health on the API port
#   3. `mockly registry serve` as UID 65532 with a fresh volume at
#      /var/lib/mockly-registry answers /readyz with "ready" (storage readable
#      and writable, so the image's ownership of that directory is right)
#
# Usage: scripts/smoke-release-image.sh <image> [<expected-version>]
#
# HTTP checks run inside the container with the image's own busybox wget, so
# no port is published and nothing else is pulled.
set -euo pipefail

IMAGE="${1:?usage: $0 <image> [<expected-version>]}"
EXPECTED_VERSION="${2:-}"
TIMEOUT="${SMOKE_TIMEOUT:-60}"

fail() { echo "::error::$*" >&2; exit 1; }

suffix="$$-${RANDOM}"
app="mockly-smoke-start-${suffix}"
reg="mockly-smoke-registry-${suffix}"
vol="mockly-smoke-registry-${suffix}"
work=$(mktemp -d)
cleanup() {
  docker rm -f "${app}" "${reg}" >/dev/null 2>&1 || true
  docker volume rm "${vol}" >/dev/null 2>&1 || true
  rm -rf "${work}"
}
trap cleanup EXIT

# wait_for <container> <url> <output-file>: polls url from inside the
# container until it answers 2xx, for at most TIMEOUT seconds.
wait_for() {
  local c="$1" url="$2" out="$3" deadline=$((SECONDS + TIMEOUT))
  until docker exec "${c}" wget -q -T 2 -O - "${url}" >"${out}" 2>/dev/null; do
    if [ "$(docker inspect -f '{{.State.Running}}' "${c}")" != true ]; then
      docker logs "${c}" >&2 || true
      fail "${c} exited before ${url} answered"
    fi
    if [ "${SECONDS}" -ge "${deadline}" ]; then
      docker logs "${c}" >&2 || true
      fail "${url} did not answer within ${TIMEOUT}s"
    fi
    sleep 0.5
  done
}

echo "── ${IMAGE}: user"
user=$(docker image inspect -f '{{.Config.User}}' "${IMAGE}")
[ "${user}" = "65532:65532" ] || fail "the image runs as '${user}', expected 65532:65532"

if [ -n "${EXPECTED_VERSION}" ]; then
  echo "── ${IMAGE}: --version"
  version=$(docker run --rm "${IMAGE}" --version)
  echo "${version}"
  [ "${version}" = "mockly version ${EXPECTED_VERSION}" ] \
    || fail "--version printed '${version}', expected 'mockly version ${EXPECTED_VERSION}'"
fi

echo "── ${IMAGE}: mockly start"
cat >"${work}/mockly.yaml" <<'EOF'
mockly:
  api:
    port: 9091
protocols:
  http:
    enabled: true
    port: 8080
    mocks:
      - id: smoke
        request:
          method: GET
          path: /smoke
        response:
          status: 200
          body: release-image-ok
EOF
# The default command (start, no -c): a /config/mockly.yaml is picked up.
docker create --name "${app}" "${IMAGE}" >/dev/null
docker cp "${work}/mockly.yaml" "${app}:/config/mockly.yaml"
docker start "${app}" >/dev/null
wait_for "${app}" http://127.0.0.1:9091/api/health "${work}/health"
echo "/api/health: $(cat "${work}/health")"
wait_for "${app}" http://127.0.0.1:8080/smoke "${work}/smoke"
[ "$(cat "${work}/smoke")" = release-image-ok ] || fail "the HTTP mock answered '$(cat "${work}/smoke")'"
echo "/smoke: $(cat "${work}/smoke")"

echo "── ${IMAGE}: mockly registry serve"
# A new named volume is filled from the image's directory, ownership included,
# as a Kubernetes volume with fsGroup 65532 is writable for the same user.
docker volume create "${vol}" >/dev/null
docker run -d --name "${reg}" --user 65532:65532 \
  -v "${vol}:/var/lib/mockly-registry" "${IMAGE}" \
  registry serve --listen :5000 --storage /var/lib/mockly-registry >/dev/null
wait_for "${reg}" http://127.0.0.1:5000/readyz "${work}/readyz"
echo "/readyz: $(cat "${work}/readyz")"
grep -q '"status":"ready"' "${work}/readyz" || fail "the registry is not fully ready (storage not writable?): $(cat "${work}/readyz")"

echo "Release image OK."
