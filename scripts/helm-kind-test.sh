#!/usr/bin/env bash
# Installs the mockly-registry Helm chart into the current Kubernetes context
# (a throwaway kind cluster: .github/workflows/helm-kind.yml) with each values
# file in helm/mockly-registry/ci/ that a bare cluster can run, and runs
# `helm test` (templates/tests/test-readyz.yaml) on each release.
#
# Usage: scripts/helm-kind-test.sh <image-repository> <image-tag>
#
# The image must already be on the cluster's nodes (`kind load docker-image`):
# it is run with pullPolicy Never. Needs helm and kubectl.
#
# Left out: homelab-values.yaml, which needs the Gateway API CRDs and a
# Gateway, the hcloud-volumes StorageClass and the offsite backup's Secret and
# host. scripts/helm-check.sh renders and validates it, and loads its
# registry.yaml in the server.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

REPO="${1:?usage: $0 <image-repository> <image-tag>}"
TAG="${2:?usage: $0 <image-repository> <image-tag>}"
CHART=helm/mockly-registry
TIMEOUT="${HELM_TIMEOUT:-3m}"

fail() { echo "::error::$*" >&2; exit 1; }

# diagnose <namespace>: what the cluster knows, for a failed install or test.
diagnose() {
  local ns="$1"
  echo "── diagnostics for namespace ${ns}" >&2
  kubectl -n "${ns}" get all,pvc,configmap,secret -o wide >&2 || true
  kubectl -n "${ns}" describe pods >&2 || true
  kubectl -n "${ns}" logs -l app.kubernetes.io/name=mockly-registry --all-containers --tail=200 >&2 || true
  kubectl -n "${ns}" get events --sort-by=.lastTimestamp >&2 || true
}

# prepare_<name> creates what a values file expects the cluster to have.
prepare_mirror() {
  local ns="$1"
  kubectl -n "${ns}" create secret generic mockly-mirror-tokens \
    --from-literal=MIRROR_READ_TOKEN=kind-read-token \
    --from-literal=UPSTREAM_TOKEN=kind-upstream-token
  kubectl -n "${ns}" apply -f - <<'EOF'
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: mirror-cache
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 1Gi
EOF
}

tested=0
for values in "${CHART}"/ci/*-values.yaml; do
  name=$(basename "${values}" -values.yaml)
  [ "${name}" = homelab ] && { echo "── ${values}: skipped (needs the homelab's Gateway, StorageClass and backup)"; continue; }
  ns="kind-${name}"
  echo "── ${values} (namespace ${ns})"
  kubectl create namespace "${ns}"
  if declare -F "prepare_${name}" >/dev/null; then
    "prepare_${name}" "${ns}"
  fi
  # The values file's own image (a published tag, a placeholder digest) is
  # replaced by the image built from this checkout.
  if ! helm install mockly "${CHART}" --namespace "${ns}" -f "${values}" \
      --set-string image.repository="${REPO}" --set-string image.tag="${TAG}" \
      --set-string image.digest= --set-string image.pullPolicy=Never \
      --wait --timeout "${TIMEOUT}"; then
    diagnose "${ns}"
    fail "${values}: helm install failed"
  fi
  if ! helm test mockly --namespace "${ns}" --logs --timeout "${TIMEOUT}"; then
    diagnose "${ns}"
    fail "${values}: helm test failed"
  fi
  helm uninstall mockly --namespace "${ns}" --wait --timeout "${TIMEOUT}"
  kubectl delete namespace "${ns}" --wait=false
  tested=$((tested + 1))
done
[ "${tested}" -gt 0 ] || fail "no values file was installed"
echo "Installed and tested ${tested} values files."
