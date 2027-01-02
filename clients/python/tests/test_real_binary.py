"""Smoke test of the driver against a real mockly binary (the unit tests use
the fake, clients/fake-mockly): start, add a mock, hit it, read its calls,
activate a scenario, set and clear a fault, reset and stop; and a mock pack
published to a local `mockly registry serve`, served with a port offset and a
path prefix, whose scenario and state are driven through the pack= helpers.
Needs MOCKLY_BINARY (go build -o /tmp/mockly ./cmd/mockly from the repo root);
skipped without it, but a failure on CI (CI=true):

    MOCKLY_BINARY=/tmp/mockly pytest tests/test_real_binary.py
"""

import os
import socket
import subprocess
import threading
import time
import urllib.error
import urllib.request

import pytest
from conftest import skip_or_fail

from mockly_driver import (
    FaultConfig,
    Mock,
    MockRequest,
    MockResponse,
    MocklyServer,
    PackEntry,
    Scenario,
    ScenarioPatch,
    pack_id,
    registry_token_env_var,
)

BIN = os.environ.get("MOCKLY_BINARY")


@pytest.fixture(autouse=True)
def _needs_binary():
    if not BIN:
        skip_or_fail("MOCKLY_BINARY not set")


def get(url: str) -> tuple[int, str]:
    try:
        with urllib.request.urlopen(url, timeout=5) as resp:
            return resp.status, resp.read().decode()
    except urllib.error.HTTPError as exc:
        return exc.code, exc.read().decode()


def hit(server: MocklyServer, path: str) -> tuple[int, str]:
    return get(server.http_base + path)


def free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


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


PACK_CONFIG = """protocols:
  http:
    enabled: true
    port: %d
    mocks:
      - id: hello
        request: {method: GET, path: /hello}
        response: {status: 200, body: 'from-pack{{state "mode"}}'}
scenarios:
  - id: down
    name: Down
    patches:
      - mock_id: hello
        status: 503
        body: pack-down
"""


def test_serves_and_drives_a_pack_from_a_local_registry(tmp_path, monkeypatch):
    monkeypatch.setenv("MOCKLY_BINARY_PATH", BIN)
    monkeypatch.setenv("MOCKLY_CACHE_DIR", str(tmp_path / "cache"))
    reg_port, served_port, offset = free_port(), free_port(), 7
    host, token = f"localhost:{reg_port}", "e2e-registry-token"

    (tmp_path / "registry.yaml").write_text(
        f'listen: "127.0.0.1:{reg_port}"\nstorage: {(tmp_path / "storage").as_posix()!r}\n'
        'tokens:\n  - name: e2e\n    env: E2E_REGISTRY_TOKEN\n    publish: ["*"]\n'
    )
    with open(tmp_path / "registry.log", "wb") as log:
        registry = subprocess.Popen(
            [BIN, "registry", "serve", "--config", str(tmp_path / "registry.yaml")],
            stdout=log,
            stderr=subprocess.STDOUT,
            env={**os.environ, "E2E_REGISTRY_TOKEN": token},
        )
    server = None
    try:
        deadline = time.monotonic() + 15
        while True:
            try:
                if get(f"http://127.0.0.1:{reg_port}/readyz")[0] == 200:
                    break
            except OSError:
                pass  # not listening yet: keep polling until the deadline
            if time.monotonic() > deadline or registry.poll() is not None:
                pytest.fail("registry not ready: " + (tmp_path / "registry.log").read_text())
            time.sleep(0.1)

        # The pack declares served_port - offset; the entry moves it to served_port.
        src = tmp_path / "src"
        src.mkdir()
        (src / "pack.yaml").write_text("description: python driver e2e pack\n")
        (src / "mockly.yaml").write_text(PACK_CONFIG % (served_port - offset))
        pub = subprocess.run(
            [BIN, "publish", str(src), "-t", f"{host}/acme/hello:1.0.0"],
            capture_output=True,
            text=True,
            env={**os.environ, registry_token_env_var(host): token},
        )
        assert pub.returncode == 0, "mockly publish: " + pub.stdout + pub.stderr

        ref = f"{host}/acme/hello:^1.0.0"
        server = MocklyServer.create(packs=[PackEntry(ref, port_offset=offset, path_prefix="/p", allow=("webhooks",))])
        pack = pack_id(ref)
        assert pack == f"{host}/acme/hello"
        url = f"http://127.0.0.1:{served_port}/p/hello"
        assert get(url) == (200, "from-pack")

        # The pack's own state namespace, not the local one.
        server.set_state({"mode": "-on"}, pack=pack)
        assert get(url) == (200, "from-pack-on")
        assert server.get_state(pack=pack) == {"mode": "-on"}
        assert "mode" not in server.get_state()

        # A scenario the pack ships, addressed with pack=.
        assert server.get_scenario("down", pack=pack).name == "Down"
        server.activate_scenario("down", pack=pack)
        assert get(url) == (503, "pack-down")
        server.deactivate_scenario("down", pack=pack)
        assert get(url) == (200, "from-pack-on")

        server.delete_state("mode", pack=pack)
        assert get(url) == (200, "from-pack")
    finally:
        if server is not None:
            server.stop()
        registry.kill()
        registry.wait()
