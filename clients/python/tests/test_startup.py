"""MocklyServer.create()'s retry on a port conflict, against the fake mockly
(tests/fixtures/fake_mockly.py): with a port-conflicts file holding N beside
it, its first N starts fail with mockly's "address already in use", and every
start appends its API port to attempts."""

import os
import shutil
import sys
import urllib.request

import pytest

from mockly_driver import MocklyServer

FAKE = os.path.join(os.path.dirname(__file__), "fixtures", "fake_mockly.py")

pytestmark = pytest.mark.skipif(sys.platform == "win32", reason="the fake mockly is a script")


@pytest.fixture
def fake(tmp_path, monkeypatch):
    binary = tmp_path / "mockly"
    shutil.copyfile(FAKE, binary)
    binary.chmod(0o755)
    monkeypatch.setenv("MOCKLY_BINARY_PATH", str(binary))
    return tmp_path


def attempts(fake) -> list[str]:
    return (fake / "attempts").read_text().split()


def test_retries_on_fresh_ports_until_the_server_starts(fake):
    (fake / "port-conflicts").write_text("2")
    server = MocklyServer.create()
    try:
        ports = attempts(fake)
        assert len(ports) == 3
        assert len(set(ports)) == 3
        assert ports[2] == str(server.api_port)
        with urllib.request.urlopen(server.api_base + "/api/protocols", timeout=2) as resp:
            assert resp.status == 200
    finally:
        server.stop()


def test_gives_up_after_three_attempts(fake):
    (fake / "port-conflicts").write_text("100")
    with pytest.raises(RuntimeError, match=r"after 3 attempts \(port conflict\):\n.*address already in use"):
        MocklyServer.create()
    assert len(attempts(fake)) == 3


def test_does_not_retry_another_failure(fake):
    (fake / "fail").write_text("Error: loading config: boom")
    with pytest.raises(RuntimeError, match="boom"):
        MocklyServer.create()
    assert len(attempts(fake)) == 1


def test_does_not_retry_a_binary_that_cannot_be_launched(fake):
    (fake / "mockly").chmod(0o644)
    with pytest.raises(RuntimeError, match="failed to launch mockly"):
        MocklyServer.create()


def test_a_chatty_stderr_does_not_block_mockly(fake):
    # mockly logs request-time errors to stderr; more than a pipe holds must
    # not hang it.
    (fake / "log-requests").write_text("")
    server = MocklyServer.create(startup_timeout_ms=5000)
    try:
        for _ in range(2):
            with urllib.request.urlopen(server.api_base + "/api/protocols", timeout=5) as resp:
                assert resp.status == 200
    finally:
        server.stop()
