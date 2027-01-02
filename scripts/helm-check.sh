#!/usr/bin/env bash
# Checks the mockly-registry Helm chart the way CI does (ci.yml, job "Helm chart"):
#
#   1. `helm lint --strict` with every values file in helm/mockly-registry/ci/
#   2. `helm template` with each of them, validated by kubeconform against the
#      Kubernetes and Gateway API schemas
#   3. the guards: values the chart must refuse to render
#   4. the registry.yaml each of them renders loads and starts a registry
#      server (internal/registry TestHelmRenderedConfig)
#   5. the chart contract of the release flow (deploy.yml): the chart is named
#      mockly-registry; packaged with an app version and image.tag unset it runs
#      ghcr.io/dever-labs/mockly:<appVersion>; and as it is in git (appVersion
#      0.0.0) it refuses to render without image.tag or image.digest
#
# The values files in ci/ therefore all name an image.tag.
#
# Needs helm. kubeconform is used when it is on PATH (or KUBECONFORM points at
# it); set REQUIRE_KUBECONFORM=1 to fail without it, as CI does. Likewise go for
# step 4, with REQUIRE_GO=1.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

CHART=helm/mockly-registry
CHART_NAME=mockly-registry
IMAGE=ghcr.io/dever-labs/mockly
# Kubernetes version to validate against, and the commit of datreeio/CRDs-catalog
# that provides the Gateway API (HTTPRoute) schema.
KUBE_VERSION="${KUBE_VERSION:-1.33.0}"
CRD_CATALOG_REF="${CRD_CATALOG_REF:-949aa8790a8382b195262b7b0655f7c91989fb62}"
KUBECONFORM="${KUBECONFORM:-kubeconform}"

fail() { echo "::error::$*" >&2; exit 1; }

have_kubeconform=1
if ! command -v "${KUBECONFORM}" >/dev/null 2>&1; then
  have_kubeconform=0
  [ "${REQUIRE_KUBECONFORM:-0}" = 1 ] && fail "kubeconform not found (KUBECONFORM=${KUBECONFORM})"
  echo "kubeconform not found: rendering only, schemas are not checked"
fi

have_go=1
if ! command -v go >/dev/null 2>&1; then
  have_go=0
  [ "${REQUIRE_GO:-0}" = 1 ] && fail "go not found"
  echo "go not found: the rendered registry.yaml is not loaded by the server"
fi

tmp=$(mktemp -d)
trap 'rm -rf "${tmp}"' EXIT
mkdir "${tmp}/rendered"

shopt -s nullglob
values_files=("${CHART}"/ci/*-values.yaml)
[ "${#values_files[@]}" -gt 0 ] || fail "no values files in ${CHART}/ci"

for values in "${values_files[@]}"; do
  echo "── ${values}"
  helm lint "${CHART}" --strict -f "${values}"
  rendered=$(helm template mockly "${CHART}" --namespace mockly-prod -f "${values}")
  printf '%s\n' "${rendered}" >"${tmp}/rendered/$(basename "${values}")"
  if [ "${have_kubeconform}" = 1 ]; then
    "${KUBECONFORM}" -strict -summary \
      -kubernetes-version "${KUBE_VERSION}" \
      -schema-location default \
      -schema-location "https://raw.githubusercontent.com/datreeio/CRDs-catalog/${CRD_CATALOG_REF}/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json" \
      <<<"${rendered}"
  fi
  # Tenant boundaries and cluster-scoped objects belong to the platform.
  forbidden=$(grep -E '^kind: (Namespace|NetworkPolicy|CiliumNetworkPolicy|ResourceQuota|LimitRange|Certificate|Issuer|ClusterIssuer|ClusterRole|ClusterRoleBinding|CustomResourceDefinition|PodMonitor|ServiceMonitor)$' <<<"${rendered}" || true)
  [ -z "${forbidden}" ] || fail "${values}: the chart must not render: ${forbidden//$'\n'/, }"
done

# A false must reach registry.yaml: dropped, the server would take its default
# (true) and delete the mirror's copies.
grep -qE '^[[:space:]]+honor_removals: false$' "${tmp}/rendered/mirror-values.yaml" \
  || fail "ci/mirror-values.yaml sets registry.upstream.honorRemovals: false, but the rendered registry.yaml does not say honor_removals: false"

if [ "${have_go}" = 1 ]; then
  echo "── the rendered registry.yaml, loaded by the server"
  MOCKLY_HELM_RENDERED_DIR="${tmp}/rendered" go test -count=1 -v -run '^TestHelmRenderedConfig$' ./internal/registry \
    || fail "a rendered registry.yaml does not load or start the server (see above)"
fi

echo "── guards"
# Each of these must be refused; "$1" says why, the rest are helm arguments.
# They are added to values that render (checked first), so a refusal is caused
# by the argument and not by the missing image version.
ok=(--set-string image.tag=9.9.9)
helm template mockly "${CHART}" "${ok[@]}" >/dev/null \
  || fail "the chart does not render with only image.tag set"
refuses() {
  local why="$1"; shift
  if helm template mockly "${CHART}" "${ok[@]}" "$@" >/dev/null 2>&1; then
    fail "the chart rendered although ${why}"
  fi
  echo "refused: ${why}"
}
# The one guard that is about the image version itself: no "${ok[@]}".
if out=$(helm template mockly "${CHART}" 2>&1); then
  fail "the chart rendered from git without image.tag or image.digest (it would run the placeholder appVersion)"
fi
grep -q "image.tag" <<<"${out}" \
  || fail "without an image version the chart failed for another reason: ${out}"
echo "refused: no image.tag or image.digest and the placeholder appVersion"
refuses "replicaCount is 2" --set replicaCount=2
refuses "a token has neither sha256 nor env" --set 'registry.tokens[0].name=t'
refuses "a token is read from the environment and no Secret is given" \
  --set 'registry.tokens[0].name=t' --set 'registry.tokens[0].env=T'
refuses "logFormat is not text or json" --set registry.logFormat=xml
refuses "the backup has no Secret" --set backup.enabled=true
refuses "the backup has no volume to copy" \
  --set backup.enabled=true --set backup.existingSecret=s --set persistence.enabled=false
refuses "the termination grace period is not above the shutdown grace" \
  --set terminationGracePeriodSeconds=20
refuses "a value is misspelled" --set registry.logformat=json
refuses "a backup exclude pattern holds a quote" \
  --set backup.enabled=true --set backup.existingSecret=s --set "backup.extraExcludes[0]=it's"
refuses "goMemLimit.percent is above 100" --set goMemLimit.percent=120
refuses "a limit is misspelled" --set registry.limits.maxConnection=10
refuses "a size has a unit the server does not read" --set-string registry.limits.minFreeBytes=1Gb
refuses "a duration is a bare number" --set registry.limits.maxUploadDuration=600
refuses "no limit is written -1 instead of -1s" --set registry.limits.maxUploadDuration=-1
refuses "no limit is written \"-1\" instead of -1s" --set-string registry.limits.maxUploadDuration=-1
refuses "upstream.indexTTL is negative" --set registry.upstream.url=https://up.example --set-string registry.upstream.indexTTL=-1s
refuses "shutdownGraceSeconds is 0 (the server would take its 30s default)" --set registry.shutdownGraceSeconds=0
refuses "a storage cap is negative" --set registry.limits.maxStorageBytes=-1
refuses "a token's expires is not an RFC 3339 time" \
  --set 'registry.tokens[0].name=t' --set-string 'registry.tokens[0].sha256=2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae' \
  --set-string 'registry.tokens[0].expires=next week' 

echo "── tokens file"
# With registry.tokensFile.enabled the tokens are in their own ConfigMap,
# mounted as a directory, and not in registry.yaml: changing them must not
# change checksum/config (which would restart the pod the server reloads).
tf=(--set-string image.tag=9.9.9 --set registry.tokensFile.enabled=true
  --set 'registry.tokens[0].name=a' --set-string 'registry.tokens[0].sha256=2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae')
one=$(helm template mockly "${CHART}" "${tf[@]}")
two=$(helm template mockly "${CHART}" "${tf[@]}" --set 'registry.tokens[0].publish[0]=x' --set-string 'registry.tokens[0].expires=2030-01-01T00:00:00Z')
sum() { grep -E '^[[:space:]]*checksum/config:' <<<"$1"; }
[ -n "$(sum "${one}")" ] || fail "no checksum/config annotation"
[ "$(sum "${one}")" = "$(sum "${two}")" ] || fail "with registry.tokensFile.enabled a token change still changes checksum/config"
grep -q 'tokens_file: /etc/mockly-registry-tokens/access.yaml' <<<"${one}" || fail "registry.yaml does not name the tokens_file"
grep -q 'name: mockly-tokens$' <<<"${one}" || fail "no tokens ConfigMap"
grep -qE '^[[:space:]]*subPath:' <<<"${one}" && fail "the tokens ConfigMap is mounted with subPath, which the kubelet never updates"
grep -q 'expires: "2030-01-01T00:00:00Z"' <<<"${two}" || fail "a token's expires is not rendered as a string"
# Without it a token change still rolls the pod (the server only reloads
# what it is given; registry.yaml has the tokens inline).
inl=(--set-string image.tag=9.9.9 --set 'registry.tokens[0].name=a' --set-string 'registry.tokens[0].sha256=2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae')
[ "$(sum "$(helm template mockly "${CHART}" "${inl[@]}")")" != "$(sum "$(helm template mockly "${CHART}" "${inl[@]}" --set 'registry.tokens[0].publish[0]=x')")" ] \
  || fail "with inline tokens a token change does not change checksum/config"
echo "tokens file: OK"

echo "── chart contract"
name=$(sed -nE 's/^name:[[:space:]]*//p' "${CHART}/Chart.yaml" | tr -d "\"' ")
[ "${name}" = "${CHART_NAME}" ] || fail "${CHART}/Chart.yaml name is '${name}', expected '${CHART_NAME}'"
helm package "${CHART}" --version 0.0.0-contract --app-version 9.9.9-contract -d "${tmp}" >/dev/null
images=$(helm template contract "${tmp}"/*.tgz | sed -nE 's/^[[:space:]-]*image:[[:space:]]*//p' | tr -d "\"' " | sort -u)
echo "${images}"
grep -qxF "${IMAGE}:9.9.9-contract" <<<"${images}" \
  || fail "with image.tag unset the chart must run ${IMAGE}:<appVersion>; it renders the images above"
# A digest without a tag is a complete reference too.
digest="sha256:$(printf '0%.0s' {1..64})"
images=$(helm template contract "${CHART}" --set-string "image.digest=${digest}" | sed -nE 's/^[[:space:]-]*image:[[:space:]]*//p' | tr -d "\"' " | sort -u)
grep -qxF "${IMAGE}@${digest}" <<<"${images}" \
  || fail "with only image.digest set the chart must run ${IMAGE}@<digest>; it renders: ${images//$'\n'/, }"

echo "Chart OK."
