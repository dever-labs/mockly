#!/usr/bin/env bash
# Runs `go test -v` with the given arguments and fails if any test was
# skipped, or if no test ran at all. For the integration steps in CI, whose
# tests skip themselves when an environment variable (MOCKLY_BINARY,
# MOCKLY_BINARY_PATH) is missing: without -v a skip looks like a pass.
#
#   scripts/go-test-no-skips.sh -tags integration -run Integration ./
set -euo pipefail

log=$(mktemp)
trap 'rm -f "${log}"' EXIT

status=0
go test -v "$@" 2>&1 | tee "${log}" || status=$?
[ "${status}" -eq 0 ] || exit "${status}"

if skipped=$(grep -E '^[[:space:]]*--- SKIP: ' "${log}"); then
  echo "::error::tests were skipped, so they did not test anything:"
  echo "${skipped}"
  exit 1
fi
if ! grep -qE '^--- PASS: ' "${log}"; then
  echo "::error::no test ran (go test $*)"
  exit 1
fi
