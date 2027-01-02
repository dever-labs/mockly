"""install() against a fake release served from a local HTTP server."""

import hashlib
import http.server
import os
import platform
import stat
import threading

import pytest

import urllib.request

from mockly_driver._install import _SecureRedirectHandler, _asset_name, _parse_checksum, install


# The names goreleaser gives the raw binaries (.goreleaser.yaml: archives
# name_template "mockly-{{ .Os }}-{{ .Arch }}", formats: [binary]).
@pytest.mark.parametrize(
    "system,machine,want",
    [
        ("Linux", "x86_64", "mockly-linux-amd64"),
        ("Linux", "aarch64", "mockly-linux-arm64"),
        ("Darwin", "x86_64", "mockly-darwin-amd64"),
        ("Darwin", "arm64", "mockly-darwin-arm64"),
        ("Windows", "AMD64", "mockly-windows-amd64.exe"),
        # No windows/arm64 build: Windows on Arm emulates x64.
        ("Windows", "ARM64", "mockly-windows-amd64.exe"),
    ],
)
def test_asset_name(system, machine, want):
    assert _asset_name(system, machine) == want


@pytest.mark.parametrize("system,machine", [("Windows", "x86"), ("FreeBSD", "amd64"), ("Linux", "i686")])
def test_asset_name_unsupported(system, machine):
    with pytest.raises(RuntimeError, match="Unsupported"):
        _asset_name(system, machine)


def sha(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def test_parse_checksum():
    listing = f"{sha(b'deb')}  mockly-linux-amd64.deb\n{sha(b'x').upper()} *mockly-linux-amd64\r\n"
    assert _parse_checksum(listing, "mockly-linux-amd64") == sha(b"x")
    assert _parse_checksum(listing, "mockly-linux") is None
    assert _parse_checksum("abc  mockly-linux-amd64\n", "mockly-linux-amd64") is None


BINARY = b"#!/bin/sh\necho fake mockly\n"


def checksums(asset: str, binary: bytes) -> bytes:
    """A checksums.txt in goreleaser's format, with the .deb/.rpm entries
    that share the binary's name prefix."""
    return f"{sha(b'deb')}  {asset}.deb\n{sha(binary)}  {asset}\n{sha(b'rpm')}  {asset}.rpm\n".encode()


@pytest.fixture
def release(monkeypatch):
    """A local HTTP server: set .files[path] = body or .handlers[path] =
    fn(handler); .requested lists the paths asked for."""
    for key in ("MOCKLY_BINARY_PATH", "MOCKLY_NO_INSTALL", "MOCKLY_VERSION", "MOCKLY_DOWNLOAD_BASE_URL",
                "HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy"):
        monkeypatch.delenv(key, raising=False)
    # The fake release is served over plain HTTP.
    monkeypatch.setenv("MOCKLY_ALLOW_INSECURE_DOWNLOAD", "1")

    class Release:
        files: dict[str, bytes] = {}
        handlers: dict = {}
        requested: list[str] = []

    rel = Release()
    rel.files, rel.handlers, rel.requested = {}, {}, []

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            rel.requested.append(self.path)
            if self.path in rel.handlers:
                rel.handlers[self.path](self)
                return
            body = rel.files.get(self.path)
            if body is None:
                self.send_error(404)
                return
            self.send_response(200)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *a):
            pass

    srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    rel.base = f"http://127.0.0.1:{srv.server_address[1]}"
    yield rel
    srv.shutdown()
    srv.server_close()


BIN_NAME = "mockly.exe" if platform.system() == "Windows" else "mockly"


def test_install_downloads_and_verifies(release, tmp_path, monkeypatch):
    asset = _asset_name()
    release.files[f"/mirror/v1.2.3/{asset}"] = BINARY
    release.files["/mirror/v1.2.3/checksums.txt"] = checksums(asset, BINARY)
    # The env var applies when no base_url is given; a trailing slash is fine.
    monkeypatch.setenv("MOCKLY_DOWNLOAD_BASE_URL", release.base + "/mirror/")
    bin_dir = tmp_path / "bin"

    got = install(version="v1.2.3", bin_dir=str(bin_dir))

    assert got == str(bin_dir / BIN_NAME)
    with open(got, "rb") as f:
        assert f.read() == BINARY
    if platform.system() != "Windows":
        assert stat.S_IMODE(os.stat(got).st_mode) == 0o755
    assert os.listdir(bin_dir) == [BIN_NAME]  # no leftover temporary file
    assert release.requested == ["/mirror/v1.2.3/checksums.txt", f"/mirror/v1.2.3/{asset}"]

    # Installed: a second install downloads nothing.
    install(version="v1.2.3", bin_dir=str(bin_dir))
    assert len(release.requested) == 2


def truncated(handler):
    # Promise the whole binary, send half, and hang up.
    handler.send_response(200)
    handler.send_header("Content-Length", str(len(BINARY)))
    handler.end_headers()
    handler.wfile.write(BINARY[: len(BINARY) // 2])
    handler.wfile.flush()
    handler.close_connection = True


@pytest.mark.parametrize(
    "case,want",
    [
        ("binary-missing", "HTTP Error 404"),
        ("checksums-missing", "checksums.txt to verify the mockly binary: HTTP Error 404"),
        ("asset-not-listed", "has no sha256 for"),
        ("mismatch", "checksum mismatch"),
        # Cut off, or IncompleteRead where http.client notices first.
        ("truncated", r"^Failed to download mockly binary from .*(cut off after|IncompleteRead)"),
    ],
)
def test_install_failures_leave_no_binary(release, tmp_path, case, want):
    asset = _asset_name()
    if case != "checksums-missing":
        listing = checksums(asset, BINARY)
        if case == "asset-not-listed":
            listing = f"{sha(BINARY)}  mockly-plan9-amd64\n".encode()
        release.files["/v1.2.3/checksums.txt"] = listing
    if case in ("checksums-missing", "asset-not-listed"):
        release.files[f"/v1.2.3/{asset}"] = BINARY
    elif case == "mismatch":
        release.files[f"/v1.2.3/{asset}"] = b"a tampered binary"
    elif case == "truncated":
        release.handlers[f"/v1.2.3/{asset}"] = truncated
    bin_dir = tmp_path / "bin"

    with pytest.raises(RuntimeError, match=want):
        install(version="v1.2.3", base_url=release.base, bin_dir=str(bin_dir), force=True)
    assert not bin_dir.exists() or os.listdir(bin_dir) == []


def test_install_binary_path_must_exist(tmp_path, monkeypatch):
    monkeypatch.setenv("MOCKLY_BINARY_PATH", str(tmp_path / "missing"))
    with pytest.raises(RuntimeError, match="MOCKLY_BINARY_PATH"):
        install(bin_dir=str(tmp_path))


def test_install_no_install_still_uses_a_staged_binary(tmp_path, monkeypatch):
    staged = tmp_path / "mockly"
    staged.write_bytes(b"staged")
    monkeypatch.setenv("MOCKLY_NO_INSTALL", "1")
    monkeypatch.setenv("MOCKLY_BINARY_PATH", str(staged))
    assert install() == str(staged)


@pytest.mark.parametrize("value", [None, "true"])
def test_install_refuses_an_http_base_url_without_the_opt_in(release, tmp_path, monkeypatch, value):
    # Only exactly 1 opts in.
    if value is None:
        monkeypatch.delenv("MOCKLY_ALLOW_INSECURE_DOWNLOAD")
    else:
        monkeypatch.setenv("MOCKLY_ALLOW_INSECURE_DOWNLOAD", value)
    with pytest.raises(RuntimeError, match=r"not https.*MOCKLY_ALLOW_INSECURE_DOWNLOAD=1"):
        install(version="v1.2.3", base_url=release.base, bin_dir=str(tmp_path / "bin"), force=True)
    assert release.requested == []


def test_every_redirect_hop_must_be_https(monkeypatch):
    monkeypatch.delenv("MOCKLY_ALLOW_INSECURE_DOWNLOAD", raising=False)
    handler = _SecureRedirectHandler()
    req = urllib.request.Request("https://github.com/a")
    assert handler.redirect_request(req, None, 302, "Found", {}, "https://objects.example.com/b") is not None
    with pytest.raises(RuntimeError, match="not https"):
        handler.redirect_request(req, None, 302, "Found", {}, "http://objects.example.com/b")
    monkeypatch.setenv("MOCKLY_ALLOW_INSECURE_DOWNLOAD", "1")
    assert handler.redirect_request(req, None, 302, "Found", {}, "http://objects.example.com/b") is not None
    assert handler.max_redirections == 10
