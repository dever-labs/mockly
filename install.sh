#!/usr/bin/env bash
# Install Mockly from GitHub Releases.
#
# Usage:
#   curl -sSfL https://raw.githubusercontent.com/dever-labs/mockly/main/install.sh | bash
#
# Environment variables:
#   MOCKLY_VERSION           - release tag to install (default: latest). While
#                              the latest release is still being published
#                              (its binaries are attached a few minutes after
#                              it appears), "latest" installs the newest
#                              release that has them.
#   INSTALL_DIR              - directory to place the binary (default: /usr/local/bin)
#   MOCKLY_DOWNLOAD_BASE_URL - where release assets are downloaded from, e.g. an
#                              Artifactory mirror of GitHub releases (default:
#                              https://github.com/dever-labs/mockly/releases/download);
#                              assets are fetched from <base>/<version>/<asset>,
#                              as the SDKs do. "latest" is still resolved on
#                              GitHub, so set MOCKLY_VERSION with a mirror.
#                              Must be https:// unless
#                              MOCKLY_ALLOW_INSECURE_DOWNLOAD=1.
#   MOCKLY_GITHUB_API_URL    - the GitHub API "latest" is resolved on
#                              (default: https://api.github.com)
#
set -euo pipefail

REPO="dever-labs/mockly"
VERSION="${MOCKLY_VERSION:-latest}"
API_URL="${MOCKLY_GITHUB_API_URL:-https://api.github.com}"
API_URL="${API_URL%/}"
INSTALL_DIR="${INSTALL_DIR:-/usr/local/bin}"
BASE_URL="${MOCKLY_DOWNLOAD_BASE_URL:-https://github.com/${REPO}/releases/download}"
BASE_URL="${BASE_URL%/}"

# checksums.txt comes from the same place as the binary, so it only catches a
# corrupted download, not a tampered one, over a connection anyone can change.
case "$BASE_URL" in
  https://*) ;;
  *)
    if [ "${MOCKLY_ALLOW_INSECURE_DOWNLOAD:-}" != 1 ]; then
      echo "MOCKLY_DOWNLOAD_BASE_URL must be an https:// URL: ${BASE_URL}" >&2
      echo "Set MOCKLY_ALLOW_INSECURE_DOWNLOAD=1 to download over it anyway." >&2
      exit 1
    fi
    echo "WARNING: downloading over an insecure connection (${BASE_URL}); the checksum does not protect against tampering." >&2
    ;;
esac

# ── Detect OS ────────────────────────────────────────────────────────────────
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$OS" in
  linux)  OS="linux"  ;;
  darwin) OS="darwin" ;;
  *)
    echo "Unsupported OS: $OS" >&2
    echo "For Windows, use install.ps1 instead:" >&2
    echo "  irm https://raw.githubusercontent.com/${REPO}/main/install.ps1 | iex" >&2
    exit 1
    ;;
esac

# ── Detect arch ───────────────────────────────────────────────────────────────
ARCH=$(uname -m)
case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *)
    echo "Unsupported architecture: $ARCH" >&2
    exit 1
    ;;
esac

BINARY_NAME="mockly-${OS}-${ARCH}"

# ── Resolve version ───────────────────────────────────────────────────────────
# has_assets <tag>: whether the release has this platform's binary and
# checksums.txt where they are downloaded from.
has_assets() {
  curl -sSfIL -o /dev/null "${BASE_URL}/$1/${BINARY_NAME}" 2>/dev/null \
    && curl -sSfIL -o /dev/null "${BASE_URL}/$1/checksums.txt" 2>/dev/null
}

# newest_with_assets: reads the GitHub API's list of releases (newest first,
# one key per line) and prints the tag of the first that is neither a draft
# nor a prerelease and lists both this platform's binary and checksums.txt.
newest_with_assets() {
  awk -v bin="\"name\": \"${BINARY_NAME}\"" -v sums='"name": "checksums.txt"' '
    function pick() { if (!found && tag != "" && !skip && hasbin && hassums) { print tag; found = 1 } }
    /"tag_name":/ {
      pick(); if (found) exit
      tag = $0; sub(/.*"tag_name": *"/, "", tag); sub(/".*/, "", tag)
      skip = 0; hasbin = 0; hassums = 0; next
    }
    /"(draft|prerelease)": *true/ { skip = 1 }
    index($0, bin) { hasbin = 1 }
    index($0, sums) { hassums = 1 }
    END { pick() }'
}

if [ "$VERSION" = "latest" ]; then
  echo "Resolving latest Mockly version..."
  VERSION=$(curl -sSfL \
    -H "Accept: application/vnd.github+json" \
    "${API_URL}/repos/${REPO}/releases/latest" \
    | grep '"tag_name"' \
    | sed -E 's/.*"tag_name": "(.*)".*/\1/')
  # A new release is created a few minutes before its binaries are attached.
  # In that window, install the newest release that has them.
  if [ -n "$VERSION" ] && ! has_assets "$VERSION"; then
    LATEST="$VERSION"
    VERSION=$(curl -sSfL \
      -H "Accept: application/vnd.github+json" \
      "${API_URL}/repos/${REPO}/releases?per_page=10" \
      | newest_with_assets) || true
    if [ -z "$VERSION" ]; then
      echo "The latest release, ${LATEST}, has no ${BINARY_NAME} yet, and no recent release has one. Set MOCKLY_VERSION explicitly." >&2
      exit 1
    fi
    echo "The latest release, ${LATEST}, has no ${BINARY_NAME} yet (it is still being published); installing ${VERSION}." >&2
  fi
fi

if [ -z "$VERSION" ]; then
  echo "Failed to resolve version. Set MOCKLY_VERSION explicitly." >&2
  exit 1
fi

# ── Download ──────────────────────────────────────────────────────────────────
DOWNLOAD_URL="${BASE_URL}/${VERSION}/${BINARY_NAME}"
CHECKSUMS_URL="${BASE_URL}/${VERSION}/checksums.txt"
TMP_FILE=$(mktemp)
TMP_CHECKSUMS=$(mktemp)
trap 'rm -f "$TMP_FILE" "$TMP_CHECKSUMS"' EXIT

echo "Installing mockly ${VERSION} (${OS}/${ARCH})..."
curl -sSfL "$DOWNLOAD_URL" -o "$TMP_FILE"

# ── Verify checksum ───────────────────────────────────────────────────────────
curl -sSfL "$CHECKSUMS_URL" -o "$TMP_CHECKSUMS"

EXPECTED_SHA256=$(grep " ${BINARY_NAME}\$" "$TMP_CHECKSUMS" | awk '{print $1}' || true)
if [ -z "$EXPECTED_SHA256" ]; then
  echo "Failed to find a checksum for ${BINARY_NAME} in ${CHECKSUMS_URL}" >&2
  exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL_SHA256=$(sha256sum "$TMP_FILE" | awk '{print $1}')
elif command -v shasum >/dev/null 2>&1; then
  ACTUAL_SHA256=$(shasum -a 256 "$TMP_FILE" | awk '{print $1}')
else
  echo "Neither sha256sum nor shasum is available; cannot verify the download." >&2
  exit 1
fi

if [ "$ACTUAL_SHA256" != "$EXPECTED_SHA256" ]; then
  echo "Checksum mismatch for ${BINARY_NAME}!" >&2
  echo "  expected: ${EXPECTED_SHA256}" >&2
  echo "  actual:   ${ACTUAL_SHA256}" >&2
  exit 1
fi
echo "Checksum verified."

# ── Install ───────────────────────────────────────────────────────────────────
chmod +x "$TMP_FILE"

if [ -w "$INSTALL_DIR" ]; then
  mv "$TMP_FILE" "${INSTALL_DIR}/mockly"
else
  sudo mv "$TMP_FILE" "${INSTALL_DIR}/mockly"
fi

echo "mockly ${VERSION} installed to ${INSTALL_DIR}/mockly"
