#!/usr/bin/env bash
# Verifies that hardcoded third-party dependency versions quoted in
# documentation match the authoritative version pinned in the relevant
# client package manifest.
#
# Mockly's own release version is tracked via the `x-release-please-version`
# marker and kept in sync automatically by release-please. Versions of
# dependencies *of* the client libraries (e.g. the Rust `testcontainers`
# crate pinned in clients/rust-testcontainers/Cargo.toml) have no such
# mechanism, so they silently drift whenever the manifest is bumped
# (including by Dependabot) without a matching doc update. This script
# catches that drift in CI. It also checks that release-please really does
# bump Mockly's own version: every marked line must name the release in
# .release-please-manifest.json and be in a file release-please-config.json
# lists, and so must the SDK crates' entries in their Cargo.lock files.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

fail=0

check() {
  local label="$1" manifest="$2" manifest_pattern="$3" doc="$4" doc_pattern="$5"

  local manifest_version doc_version
  manifest_version=$(grep -oP "$manifest_pattern" "$manifest" | head -1)
  doc_version=$(grep -oP "$doc_pattern" "$doc" | head -1)

  if [[ -z "$manifest_version" || -z "$doc_version" ]]; then
    echo "::error::$label: could not extract a version from $manifest or $doc (pattern may need updating)"
    fail=1
    return
  fi

  if [[ "$manifest_version" != "$doc_version" ]]; then
    echo "::error::$label: version drift — $manifest has '$manifest_version' but $doc has '$doc_version'"
    fail=1
  fi
}

check "docs/clients/rust.md: testcontainers crate" \
  clients/rust-testcontainers/Cargo.toml 'testcontainers = \{ version = "\K[^"]+' \
  docs/clients/rust.md 'testcontainers = \{ version = "\K[^"]+'

check "clients/rust-testcontainers/README.md: testcontainers crate" \
  clients/rust-testcontainers/Cargo.toml 'testcontainers = \{ version = "\K[^"]+' \
  clients/rust-testcontainers/README.md 'testcontainers = \{ version = "\K[^"]+'

# Lines carrying the x-release-please-version marker are only bumped when their
# file is one of release-please-config.json's extra-files; a file left out keeps
# the version it was written with (docs/clients/index.md sat at 0.15.0 while
# the release was 0.18.0). Every marked line must name the current release.
release=$(grep -oP '"\.": "\K[^"]+' .release-please-manifest.json)
while IFS=: read -r file line text; do
  if ! grep -qF "\"$file\"" release-please-config.json; then
    echo "::error file=$file,line=$line::$file has an x-release-please-version marker but is not in release-please-config.json's extra-files, so release-please never bumps it"
    fail=1
  fi
  if ! grep -qE "(^|[^0-9.])v?${release//./\\.}([^0-9.]|$)" <<<"$text"; then
    echo "::error file=$file,line=$line::$file:$line is marked x-release-please-version but does not name the current release $release: $text"
    fail=1
  fi
done < <(git grep -nE 'x-release-please-version' -- ':!CHANGELOG.md' ':!scripts/check-doc-versions.sh' \
  | grep -E ':[0-9]+:.*[0-9]+\.[0-9]+\.[0-9]+')

# The SDK crates' own entries in their Cargo.lock files (bumped by
# release-please through extra-files, as the lock is not regenerated on release).
for entry in clients/rust/Cargo.lock:mockly-driver \
  clients/rust-testcontainers/Cargo.lock:mockly-driver \
  clients/rust-testcontainers/Cargo.lock:mockly-testcontainers; do
  lock=${entry%%:*} crate=${entry#*:}
  locked=$(grep -A1 -xF "name = \"$crate\"" "$lock" | grep -oP '^version = "\K[^"]+' || true)
  if [[ "$locked" != "$release" ]]; then
    echo "::error file=$lock::$lock pins $crate at '${locked}', not the current release $release (run cargo update -p $crate in $(dirname "$lock"))"
    fail=1
  fi
done

if [[ "$fail" -ne 0 ]]; then
  echo
  echo "One or more documented dependency versions are out of sync with their source manifest."
  echo "Update the doc(s) above to match, then re-run this check."
  exit 1
fi

echo "All documented dependency versions match their source manifests, and every x-release-please-version line and SDK Cargo.lock entry names $release."
