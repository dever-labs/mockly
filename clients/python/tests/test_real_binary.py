"""Smoke test of the driver against a real mockly binary (the unit tests use
tests/fixtures/fake_mockly.py): start, add a mock, hit it, read its calls,
activate a scenario, set and clear a fault, reset and stop. Needs
MOCKLY_E2E_BINARY (go build -o /tmp/mockly ./cmd/mockly from the repo root);
skipped without it:

    MOCKLY_E2E_BINARY=/tmp/mockly pytest tests/test_real_binary.py
"""

import os
import threading
import urllib.error
import urllib.request

import pytest

from mockly_driver import (
    FaultConfig,
    Mock,
    MockRequest,
    MockResponse,
    MocklyServer,
    Scenario,
    ScenarioPatch,
)

BIN = os.environ.get("MOCKLY_E2E_BINARY")

pytestmark = pytest.mark.skipif(not BIN, reason="MOCKLY_E2E_BINARY not set")


def hit(server: MocklyServer, path: str) -> tuple[int, str]:
    try:
        with urllib.request.urlopen(server.http_base + path, timeout=5) as resp:
            return resp.status, resp.read().decode()
    except urllib.error.HTTPError as exc:
        return exc.code, exc.read().decode()


def test_drives_a_real_mockly(monkeypatch):
    monkeypatch.setenv("MOCKLY_BINARY_PATH", BIN)
    server = MocklyServer.create(
        scenarios=[
            Scenario(
                id="from-config",
                name="From config",
                patches=[ScenarioPatch(mock_id="hello", status=201, body="configured")],
            )
        ]
    )
    try:
        server.add_mock(Mock(id="hello", request=MockRequest(method="GET", path="/hello"), response=MockResponse(status=200, body="hi")))
        assert hit(server, "/hello") == (200, "hi")

        calls = server.get_calls("hello")
        assert calls.count == 1 and calls.calls[0].path == "/hello"
        threading.Thread(target=hit, args=(server, "/hello")).start()
        assert server.wait_for_calls("hello", 2, timeout_seconds=5).count >= 2

        # A scenario from the generated config, and one created through the API.
        server.activate_scenario("from-config")
        assert hit(server, "/hello") == (201, "configured")
        server.deactivate_scenario("from-config")
        server.create_scenario(Scenario(id="down", name="Down", patches=[ScenarioPatch(mock_id="hello", status=503, body="down")]))
        server.activate_scenario("down")
        assert hit(server, "/hello") == (503, "down")
        assert server.list_active_scenarios().active == ["down"]
        server.deactivate_scenario("down")

        server.set_fault(FaultConfig(enabled=True, status=502))
        assert hit(server, "/hello")[0] == 502
        server.clear_fault()
        assert hit(server, "/hello") == (200, "hi")

        server.reset()
        assert "hello" not in [m.id for m in server.list_mocks()]
    finally:
        server.stop()
    with pytest.raises(urllib.error.URLError):
        urllib.request.urlopen(server.api_base + "/api/protocols", timeout=2)
