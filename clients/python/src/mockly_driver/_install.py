"""Binary download and location helpers for mockly-driver."""

import hashlib
import http.client
import os
import platform
import sys
import tempfile
import urllib.request

try:
    from importlib.metadata import version as _pkg_version
    _DEFAULT_VERSION = "v" + _pkg_version("mockly-driver")
except Exception:
    _DEFAULT_VERSION = "v0.19.0"  # x-release-please-version

_DEFAULT_BASE_URL = "https://github.com/dever-labs/mockly/releases/download"


def _exe_suffix() -> str:
    return ".exe" if platform.system() == "Windows" else ""


def _asset_name(system: str | None = None, machine: str | None = None) -> str:
    """The release asset holding the binary for a platform.system() /
    platform.machine() pair (the current one by default): goreleaser's
    archive name_template "mockly-{{ .Os }}-{{ .Arch }}" (.goreleaser.yaml),
    with ".exe" on Windows. Windows has an amd64 build only, which Windows on
    Arm runs emulated."""
    system = (system if system is not None else platform.system()).lower()
    machine = (machine if machine is not None else platform.machine()).lower()

    if machine in ("x86_64", "amd64"):
        arch = "amd64"
    elif machine in ("arm64", "aarch64"):
        arch = "arm64"
    else:
        raise RuntimeError(f"Unsupported architecture: {machine}")

    if system == "linux":
        os_name = "linux"
    elif system == "darwin":
        os_name = "darwin"
    elif system == "windows":
        os_name = "windows"
        arch = "amd64"  # no windows/arm64 build: Windows on Arm runs amd64 emulated
    else:
        raise RuntimeError(f"Unsupported OS: {system}")

    suffix = ".exe" if os_name == "windows" else ""
    return f"mockly-{os_name}-{arch}{suffix}"


# The release asset listing every other asset's sha256 (goreleaser's
# checksum.name_template in .goreleaser.yaml). A mirror set with
# MOCKLY_DOWNLOAD_BASE_URL must serve it beside the binaries.
_CHECKSUMS_ASSET = "checksums.txt"


# MOCKLY_ALLOW_INSECURE_DOWNLOAD=1 (exactly 1, as install.sh) allows an
# http:// base URL and redirects to http.
_ALLOW_INSECURE_ENV = "MOCKLY_ALLOW_INSECURE_DOWNLOAD"


def _allow_insecure() -> bool:
    return os.environ.get(_ALLOW_INSECURE_ENV) == "1"


def _require_secure(url: str) -> None:
    """Refuse a URL that isn't https unless MOCKLY_ALLOW_INSECURE_DOWNLOAD=1:
    checksums.txt comes from the same origin as the binary, so over http it
    proves nothing."""
    if url.startswith("https://") or _allow_insecure():
        return
    raise RuntimeError(
        f"Refusing to download Mockly from {url}: not https. Use an https mirror, or set "
        f"{_ALLOW_INSECURE_ENV}=1 to allow it (checksums.txt then comes over the same insecure connection)."
    )


class _SecureRedirectHandler(urllib.request.HTTPRedirectHandler):
    """Follows at most 10 redirects (urllib's limit), each of which must be
    https unless MOCKLY_ALLOW_INSECURE_DOWNLOAD=1."""

    max_redirections = 10

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        _require_secure(newurl)
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def _parse_checksum(listing: str, asset: str) -> str | None:
    """Find asset's sha256 in a sha256sum-style listing ("<hex>  <name>" per
    line; a "*" before the name marks binary mode)."""
    for line in listing.splitlines():
        fields = line.split()
        if len(fields) != 2 or fields[1].lstrip("*") != asset:
            continue
        if len(fields[0]) == 64 and all(c in "0123456789abcdefABCDEF" for c in fields[0]):
            return fields[0].lower()
    return None


def get_binary_path(bin_dir: str | None = None) -> str | None:
    """Return the path to an existing mockly binary, or None if not found.

    Search order:
    1. MOCKLY_BINARY_PATH environment variable (if set and file exists)
    2. <bin_dir>/mockly[.exe] (if bin_dir provided and file exists)
    3. <cwd>/bin/mockly[.exe]
    """
    env_path = os.environ.get("MOCKLY_BINARY_PATH")
    if env_path:
        return env_path if os.path.isfile(env_path) else None

    suffix = _exe_suffix()
    name = f"mockly{suffix}"

    if bin_dir:
        candidate = os.path.join(bin_dir, name)
        if os.path.isfile(candidate):
            return candidate

    cwd_candidate = os.path.join(os.getcwd(), "bin", name)
    if os.path.isfile(cwd_candidate):
        return cwd_candidate

    return None


def install(
    version: str | None = None,
    base_url: str | None = None,
    bin_dir: str | None = None,
    force: bool = False,
) -> str:
    """Download the mockly binary and return its path.

    The download is checked against the release's checksums.txt.

    Respects:
    - MOCKLY_BINARY_PATH — return it if the file exists, raise if it doesn't
    - MOCKLY_NO_INSTALL  — raise RuntimeError instead of downloading
    - MOCKLY_VERSION     — version override
    - MOCKLY_DOWNLOAD_BASE_URL — base URL override
    - HTTPS_PROXY / HTTP_PROXY — proxy for downloads
    """
    env_path = os.environ.get("MOCKLY_BINARY_PATH")
    if env_path:
        if os.path.isfile(env_path):
            return env_path
        raise RuntimeError(f"MOCKLY_BINARY_PATH is set to {env_path!r} but the file does not exist")

    version = version or os.environ.get("MOCKLY_VERSION") or _DEFAULT_VERSION
    base_url = (base_url or os.environ.get("MOCKLY_DOWNLOAD_BASE_URL") or _DEFAULT_BASE_URL).rstrip("/")

    suffix = _exe_suffix()
    name = f"mockly{suffix}"
    dest_dir = bin_dir or os.path.join(os.getcwd(), "bin")
    dest_path = os.path.join(dest_dir, name)

    if not force and os.path.isfile(dest_path):
        return dest_path

    if os.environ.get("MOCKLY_NO_INSTALL"):
        raise RuntimeError(
            "MOCKLY_NO_INSTALL is set; refusing to download the mockly binary. "
            "Provide a pre-staged binary via MOCKLY_BINARY_PATH or disable MOCKLY_NO_INSTALL."
        )

    # Only https, unless opted out, before any request.
    _require_secure(base_url)
    if not base_url.startswith("https://"):
        print(
            f"WARNING: downloading over an insecure connection ({base_url}); "
            "the checksum does not protect against tampering.",
            file=sys.stderr,
        )

    asset = _asset_name()
    url = f"{base_url}/{version}/{asset}"
    checksums_url = f"{base_url}/{version}/{_CHECKSUMS_ASSET}"

    os.makedirs(dest_dir, exist_ok=True)

    proxy_url = os.environ.get("HTTPS_PROXY") or os.environ.get("HTTP_PROXY")
    if proxy_url:
        proxy_handler = urllib.request.ProxyHandler({"https": proxy_url, "http": proxy_url})
        opener = urllib.request.build_opener(proxy_handler, _SecureRedirectHandler)
    else:
        opener = urllib.request.build_opener(_SecureRedirectHandler)

    try:
        with opener.open(checksums_url) as resp:
            listing = resp.read(1 << 20).decode("utf-8", errors="replace")
    except (OSError, http.client.HTTPException) as exc:
        raise RuntimeError(f"Failed to download {checksums_url} to verify the mockly binary: {exc}") from exc
    want = _parse_checksum(listing, asset)
    if want is None:
        raise RuntimeError(f"{checksums_url} has no sha256 for {asset}")

    print(f"Downloading mockly {version} from {url} …", file=sys.stderr)
    # A temporary file beside the binary, moved into place once verified, so
    # a failed or corrupt download never leaves a binary at dest_path.
    fd, tmp_path = tempfile.mkstemp(prefix=".mockly-download-", dir=dest_dir)
    try:
        digest = hashlib.sha256()
        try:
            with os.fdopen(fd, "wb") as fh, opener.open(url) as resp:
                size = 0
                while chunk := resp.read(1 << 16):
                    size += len(chunk)
                    digest.update(chunk)
                    fh.write(chunk)
                expected = resp.headers.get("Content-Length")
                if expected is not None and expected.isdigit() and size != int(expected):
                    raise RuntimeError(
                        f"Failed to download mockly binary from {url}: "
                        f"the download was cut off after {size} of {expected} bytes"
                    )
        except (OSError, http.client.HTTPException) as exc:
            # IncompleteRead (an HTTPException) is a truncated download.
            raise RuntimeError(f"Failed to download mockly binary from {url}: {exc}") from exc
        got = digest.hexdigest()
        if got != want:
            raise RuntimeError(
                f"checksum mismatch for {url}: {_CHECKSUMS_ASSET} lists sha256 {want}, the download has {got}"
            )
        # Make executable on Unix (mkstemp created it 0600)
        if platform.system() != "Windows":
            os.chmod(tmp_path, 0o755)
        os.replace(tmp_path, dest_path)
    finally:
        if os.path.exists(tmp_path):
            os.remove(tmp_path)

    return dest_path


def main() -> None:  # pragma: no cover
    """Entry point for the ``mockly-install`` CLI script."""
    import argparse

    parser = argparse.ArgumentParser(description="Download the mockly binary")
    parser.add_argument("--version", default=None, help="Version to download (default: v0.1.0)")
    parser.add_argument("--base-url", default=None, help="Override download base URL")
    parser.add_argument("--bin-dir", default=None, help="Directory to place binary (default: <cwd>/bin)")
    parser.add_argument("--force", action="store_true", help="Re-download even if already installed")
    args = parser.parse_args()

    path = install(version=args.version, base_url=args.base_url, bin_dir=args.bin_dir, force=args.force)
    print(path)
