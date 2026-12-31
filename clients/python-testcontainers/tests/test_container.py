from dataclasses import asdict
from pathlib import Path
from unittest.mock import MagicMock

import pytest

from mockly_testcontainers import MocklyContainer
from mockly_testcontainers._types import (
    ActiveScenariosResponse,
    CallEntry,
    FaultConfig,
    Mock,
    MockRequest,
    MockResponse,
    MockResponsePatch,
    MocklyServerOptions,
    Scenario,
    ScenarioPatch,
)
from mockly_testcontainers.container import (
    API_PORT,
    CONTAINER_CONFIG_PATH,
    DEFAULT_CONFIG,
    DEFAULT_IMAGE,
    HTTP_PORT,
)


def test_default_image():
    assert DEFAULT_IMAGE == "ghcr.io/dever-labs/mockly:latest"


def test_default_ports():
    assert HTTP_PORT == 8090
    assert API_PORT == 9091


def test_with_inline_config():
    container = MocklyContainer()
    yaml = "protocols:\n  http:\n    enabled: true"
    result = container.with_inline_config(yaml)
    assert result is container
    assert container._config_yaml == yaml


def test_default_config_contains_api_port():
    container = MocklyContainer()
    assert container._config_yaml == DEFAULT_CONFIG
    assert "api:\n    port: 9091" in container._config_yaml


def test_configure_sets_command_and_mounts_config():
    container = MocklyContainer().with_inline_config("mockly:\n  api:\n    port: 9091\n")

    try:
        container._configure()

        assert container._command == f"start -c {CONTAINER_CONFIG_PATH}"
        assert container._config_host_path is not None
        assert Path(container._config_host_path).read_text() == container._config_yaml
        assert container.volumes[container._config_host_path] == {
            "bind": CONTAINER_CONFIG_PATH,
            "mode": "ro",
        }
    finally:
        container._cleanup_config_file()


def test_mock_json_serialization():
    mock = Mock(
        id="test",
        request=MockRequest(method="GET", path="/hello"),
        response=MockResponse(status=200, body="world"),
    )
    data = asdict(mock)
    assert data["id"] == "test"
    assert data["request"]["method"] == "GET"
    assert data["response"]["status"] == 200


def test_add_mock_posts_serialized_body():
    container = MocklyContainer()
    container._request = MagicMock()

    mock = Mock(
        id="test",
        request=MockRequest(method="GET", path="/hello"),
        response=MockResponse(status=200, body="world"),
    )

    container.add_mock(mock)

    container._request.assert_called_once_with(
        "POST",
        "/api/mocks/http",
        {
            "id": "test",
            "request": {"method": "GET", "path": "/hello"},
            "response": {"status": 200, "body": "world"},
        },
        expected=(200, 201),
    )


def test_set_fault_posts_config():
    container = MocklyContainer()
    container._request = MagicMock()

    container.set_fault(FaultConfig(enabled=True, delay="50ms", error_rate=0.1, status=503))

    container._request.assert_called_once_with(
        "POST",
        "/api/fault/http",
        {"enabled": True, "delay": "50ms", "error_rate": 0.1, "status": 503},
        expected=(200,),
    )


def test_get_logs_returns_call_entries():
    container = MocklyContainer()
    container._request = MagicMock(return_value=b'[{"matched_id":"users"}]')

    logs = container.get_logs()

    assert logs == [
        CallEntry(
            id="",
            timestamp="",
            protocol="",
            path="",
            duration_ms=0,
            matched_id="users",
        )
    ]
    container._request.assert_called_once_with("GET", "/api/logs", expected=(200,))


def test_get_logs_with_matched_id_adds_query_param():
    container = MocklyContainer()
    container._request = MagicMock(return_value=b"[]")

    container.get_logs("users/mock")

    container._request.assert_called_once_with(
        "GET",
        "/api/logs?matched_id=users%2Fmock",
        expected=(200,),
    )


def test_get_logs_count_returns_count():
    container = MocklyContainer()
    container._request = MagicMock(return_value=b'{"count":3}')

    count = container.get_logs_count("users")

    assert count == 3
    container._request.assert_called_once_with(
        "GET",
        "/api/logs/count?matched_id=users",
        expected=(200,),
    )


def test_delete_mock_accepts_200():
    container = MocklyContainer()
    container._request = MagicMock()

    container.delete_mock("mock-id")

    container._request.assert_called_once_with(
        "DELETE",
        "/api/mocks/http/mock-id",
        expected=(200,),
    )


def test_wait_for_calls_posts_expected_payload():
    container = MocklyContainer()
    container._request = MagicMock(return_value=b'{"mock_id":"m1","count":2,"calls":[]}')

    result = container.wait_for_calls("m1", count=2, timeout_seconds=15)

    assert result.mock_id == "m1"
    assert result.count == 2
    container._request.assert_called_once_with(
        "POST",
        "/api/calls/http/m1/wait",
        {"count": 2, "timeout": "15s"},
        expected=(200,),
    )


def test_with_options_renders_scenarios_into_config():
    container = MocklyContainer().with_options(
        MocklyServerOptions(
            scenarios=[
                Scenario(
                    id="happy-path",
                    name="Happy path",
                    description="switch response",
                    patches=[
                        ScenarioPatch(
                            mock_id="users",
                            status=201,
                            body="created",
                            headers={"X-Test": "1"},
                            delay="10ms",
                            disabled=False,
                        )
                    ],
                )
            ]
        )
    )

    assert "scenarios:" in container._config_yaml
    assert 'id: "happy-path"' in container._config_yaml
    assert 'name: "Happy path"' in container._config_yaml
    assert 'description: "switch response"' in container._config_yaml
    assert 'mock_id: "users"' in container._config_yaml
    assert "status: 201" in container._config_yaml
    assert 'body: "created"' in container._config_yaml
    assert '"X-Test": "1"' in container._config_yaml
    assert 'delay: "10ms"' in container._config_yaml
    assert "disabled: false" in container._config_yaml


def test_list_mocks_parses_json_array():
    container = MocklyContainer()
    container._request = MagicMock(
        return_value=b'[{"id":"m1","request":{"method":"GET","path":"/a"},"response":{"status":200}}]'
    )

    mocks = container.list_mocks()

    assert mocks == [
        Mock(id="m1", request=MockRequest(method="GET", path="/a"), response=MockResponse(status=200))
    ]
    container._request.assert_called_once_with("GET", "/api/mocks/http", expected=(200,))


def test_update_mock_puts_serialized_body():
    container = MocklyContainer()
    container._request = MagicMock(
        return_value=b'{"id":"m1","request":{"method":"GET","path":"/a"},"response":{"status":201}}'
    )

    mock = Mock(id="m1", request=MockRequest(method="GET", path="/a"), response=MockResponse(status=201))
    result = container.update_mock("m1", mock)

    assert result.response.status == 201
    container._request.assert_called_once_with(
        "PUT",
        "/api/mocks/http/m1",
        {
            "id": "m1",
            "request": {"method": "GET", "path": "/a"},
            "response": {"status": 201},
        },
        expected=(200,),
    )


def test_get_state_returns_map():
    container = MocklyContainer()
    container._request = MagicMock(return_value=b'{"env":"prod"}')

    state = container.get_state()

    assert state == {"env": "prod"}
    container._request.assert_called_once_with("GET", "/api/state", expected=(200,))


def test_set_state_posts_and_returns_map():
    container = MocklyContainer()
    container._request = MagicMock(return_value=b'{"env":"prod"}')

    result = container.set_state({"env": "prod"})

    assert result == {"env": "prod"}
    container._request.assert_called_once_with("POST", "/api/state", {"env": "prod"}, expected=(200,))


def test_delete_state_sends_delete():
    container = MocklyContainer()
    container._request = MagicMock()

    container.delete_state("env")

    container._request.assert_called_once_with("DELETE", "/api/state/env", expected=(200,))


def test_reset_posts_to_reset_endpoint():
    container = MocklyContainer()
    container._request = MagicMock()

    container.reset()

    container._request.assert_called_once_with("POST", "/api/reset", expected=(200,))


def test_activate_scenario_posts_to_activate_endpoint():
    container = MocklyContainer()
    container._request = MagicMock()

    container.activate_scenario("sc1")

    container._request.assert_called_once_with("POST", "/api/scenarios/sc1/activate", expected=(200,))


def test_deactivate_scenario_posts_to_deactivate_endpoint():
    container = MocklyContainer()
    container._request = MagicMock()

    container.deactivate_scenario("sc1")

    container._request.assert_called_once_with("POST", "/api/scenarios/sc1/deactivate", expected=(200,))


def test_list_scenarios_parses_json_array():
    container = MocklyContainer()
    container._request = MagicMock(return_value=b'[{"id":"sc1","name":"Scenario","patches":[]}]')

    scenarios = container.list_scenarios()

    assert scenarios == [Scenario(id="sc1", name="Scenario", patches=[])]
    container._request.assert_called_once_with("GET", "/api/scenarios", expected=(200,))


def test_create_scenario_posts_and_parses_response():
    container = MocklyContainer()
    container._request = MagicMock(return_value=b'{"id":"sc1","name":"Scenario","patches":[]}')

    scenario = Scenario(id="sc1", name="Scenario", patches=[])
    result = container.create_scenario(scenario)

    assert result == scenario
    container._request.assert_called_once_with(
        "POST",
        "/api/scenarios",
        {"id": "sc1", "name": "Scenario", "patches": []},
        expected=(201,),
    )


def test_get_scenario_fetches_by_id():
    container = MocklyContainer()
    container._request = MagicMock(return_value=b'{"id":"sc1","name":"Scenario","patches":[]}')

    result = container.get_scenario("sc1")

    assert result.id == "sc1"
    container._request.assert_called_once_with("GET", "/api/scenarios/sc1", expected=(200,))


def test_update_scenario_puts_and_parses_response():
    container = MocklyContainer()
    container._request = MagicMock(return_value=b'{"id":"sc1","name":"Updated","patches":[]}')

    scenario = Scenario(id="sc1", name="Updated", patches=[])
    result = container.update_scenario("sc1", scenario)

    assert result.name == "Updated"
    container._request.assert_called_once_with(
        "PUT",
        "/api/scenarios/sc1",
        {"id": "sc1", "name": "Updated", "patches": []},
        expected=(200,),
    )


def test_delete_scenario_sends_delete():
    container = MocklyContainer()
    container._request = MagicMock()

    container.delete_scenario("sc1")

    container._request.assert_called_once_with("DELETE", "/api/scenarios/sc1", expected=(200,))


def test_list_active_scenarios_parses_response():
    container = MocklyContainer()
    container._request = MagicMock(
        return_value=b'{"active":["sc1"],"scenarios":[{"id":"sc1","name":"Scenario","patches":[]}]}'
    )

    result = container.list_active_scenarios()

    assert result == ActiveScenariosResponse(
        active=["sc1"], scenarios=[Scenario(id="sc1", name="Scenario", patches=[])]
    )
    container._request.assert_called_once_with("GET", "/api/scenarios/active", expected=(200,))


def test_clear_fault_sends_delete():
    container = MocklyContainer()
    container._request = MagicMock()

    container.clear_fault()

    container._request.assert_called_once_with("DELETE", "/api/fault", expected=(200,))


def test_clear_logs_sends_delete():
    container = MocklyContainer()
    container._request = MagicMock()

    container.clear_logs()

    container._request.assert_called_once_with("DELETE", "/api/logs", expected=(200,))


def test_get_calls_fetches_summary():
    container = MocklyContainer()
    container._request = MagicMock(return_value=b'{"mock_id":"m1","count":4,"calls":[]}')

    result = container.get_calls("m1")

    assert result.mock_id == "m1"
    assert result.count == 4
    container._request.assert_called_once_with("GET", "/api/calls/http/m1", expected=(200,))


def test_clear_calls_sends_delete():
    container = MocklyContainer()
    container._request = MagicMock()

    container.clear_calls("m1")

    container._request.assert_called_once_with("DELETE", "/api/calls/http/m1", expected=(200,))


def test_clear_all_calls_sends_delete():
    container = MocklyContainer()
    container._request = MagicMock()

    container.clear_all_calls()

    container._request.assert_called_once_with("DELETE", "/api/calls/http", expected=(200,))


def test_patch_mock_serializes_patch_body():
    container = MocklyContainer()
    container._request = MagicMock(
        return_value=b'{"id":"users","request":{"method":"GET","path":"/users"},"response":{"status":201}}'
    )

    result = container.patch_mock("users", MockResponsePatch(status=201))

    assert result.response.status == 201
    container._request.assert_called_once_with(
        "PATCH",
        "/api/mocks/http/users",
        {"status": 201},
        expected=(200,),
    )


_PACK = "reg.example.com/acme/pay"
_PACK_Q = "pack=reg.example.com%2Facme%2Fpay"


@pytest.mark.parametrize(
    "call, body, method, with_pack, bare",
    [
        (lambda c, **kw: c.get_calls("m1", **kw), b'{"mock_id":"m1","count":0,"calls":[]}',
         "GET", f"/api/calls/http/m1?{_PACK_Q}", "/api/calls/http/m1"),
        (lambda c, **kw: c.clear_calls("m1", **kw), b"",
         "DELETE", f"/api/calls/http/m1?{_PACK_Q}", "/api/calls/http/m1"),
        (lambda c, **kw: c.wait_for_calls("m1", 1, 1, **kw), b'{"mock_id":"m1","count":1,"calls":[]}',
         "POST", f"/api/calls/http/m1/wait?{_PACK_Q}", "/api/calls/http/m1/wait"),
        (lambda c, **kw: c.get_logs("m1", **kw), b"[]",
         "GET", f"/api/logs?matched_id=m1&{_PACK_Q}", "/api/logs?matched_id=m1"),
        (lambda c, **kw: c.get_logs_count("m1", **kw), b'{"count":0}',
         "GET", f"/api/logs/count?matched_id=m1&{_PACK_Q}", "/api/logs/count?matched_id=m1"),
        (lambda c, **kw: c.get_scenario("sc1", **kw), b'{"id":"sc1","name":"sc1","patches":[]}',
         "GET", f"/api/scenarios/sc1?{_PACK_Q}", "/api/scenarios/sc1"),
        (lambda c, **kw: c.activate_scenario("sc1", **kw), b"",
         "POST", f"/api/scenarios/sc1/activate?{_PACK_Q}", "/api/scenarios/sc1/activate"),
        (lambda c, **kw: c.deactivate_scenario("sc1", **kw), b"",
         "POST", f"/api/scenarios/sc1/deactivate?{_PACK_Q}", "/api/scenarios/sc1/deactivate"),
        (lambda c, **kw: c.get_state(**kw), b"{}",
         "GET", f"/api/state?{_PACK_Q}", "/api/state"),
        (lambda c, **kw: c.set_state({"k": "v"}, **kw), b'{"k":"v"}',
         "POST", f"/api/state?{_PACK_Q}", "/api/state"),
        (lambda c, **kw: c.delete_state("k", **kw), b"",
         "DELETE", f"/api/state/k?{_PACK_Q}", "/api/state/k"),
    ],
    ids=["get_calls", "clear_calls", "wait_for_calls", "get_logs", "get_logs_count",
         "get_scenario", "activate_scenario", "deactivate_scenario",
         "get_state", "set_state", "delete_state"],
)
def test_pack_is_sent_only_when_given(call, body, method, with_pack, bare):
    container = MocklyContainer()
    container._request = MagicMock(return_value=body)

    call(container, pack=_PACK)
    call(container)

    paths = [(c.args[0], c.args[1]) for c in container._request.call_args_list]
    assert paths == [(method, with_pack), (method, bare)]


def test_get_logs_parses_matched_source():
    container = MocklyContainer()
    container._request = MagicMock(return_value=b'[{"matched_id":"m1","matched_source":"reg.example.com/acme/pay"}]')

    logs = container.get_logs("m1", pack=_PACK)

    assert logs[0].matched_source == _PACK


# A newer server adds fields (effective_path and source on a mock,
# near_misses on a log entry, and more later): parsing must ignore them.
def test_responses_with_unknown_fields_parse():
    container = MocklyContainer()
    container._request = MagicMock(return_value=b'[{"effective_path":"/svc/ping","source":"reg.example.com/acme/pay","future":{"id":"nested"},"id":"m1","request":{"method":"GET","path":"/ping","x":1},"response":{"status":201,"y":[1]}}]')
    [mock] = container.list_mocks()
    assert (mock.id, mock.request.path, mock.response.status) == ("m1", "/ping", 201)
    container._request = MagicMock(return_value=b'[{"near_misses":[{"mock_id":"m2","reason":"path"}],"future":true,"id":"c1","timestamp":"t","protocol":"http","path":"/x","duration_ms":1,"matched_id":"m1"}]')
    [entry] = container.get_logs()
    assert (entry.id, entry.matched_id) == ("c1", "m1")
