from dataclasses import dataclass, field
from typing import Optional, Union

from ._pack import PackEntry


@dataclass
class MockRequest:
    method: str
    path: str
    headers: dict[str, str] = field(default_factory=dict)


@dataclass
class MockResponse:
    status: int
    body: str = ""
    headers: dict[str, str] = field(default_factory=dict)
    delay: Optional[str] = None


@dataclass
class MockResponsePatch:
    status: Optional[int] = None
    body: Optional[str] = None
    headers: Optional[dict[str, str]] = None
    delay: Optional[str] = None


@dataclass
class Mock:
    id: str
    request: MockRequest
    response: MockResponse


@dataclass
class ScenarioPatch:
    mock_id: str
    status: Optional[int] = None
    body: Optional[str] = None
    headers: Optional[dict[str, str]] = None
    delay: Optional[str] = None
    disabled: Optional[bool] = None


@dataclass
class Scenario:
    id: str
    name: str
    patches: list[ScenarioPatch]
    description: Optional[str] = None


@dataclass
class ActiveScenariosResponse:
    active: list[str] = field(default_factory=list)
    scenarios: list[Scenario] = field(default_factory=list)


@dataclass
class CallEntry:
    id: str
    timestamp: str
    protocol: str
    path: str
    duration_ms: int
    method: Optional[str] = None
    status: Optional[int] = None
    headers: dict[str, str] = field(default_factory=dict)
    body: Optional[str] = None
    matched_id: Optional[str] = None
    path_params: dict[str, str] = field(default_factory=dict)
    # The mock pack ("host/namespace/name") the matched mock came from; None
    # for a local mock or an unmatched request. Last, so that positional
    # construction stays as it was.
    matched_source: Optional[str] = None


@dataclass
class CallSummary:
    mock_id: str
    count: int
    calls: list["CallEntry"] = field(default_factory=list)


@dataclass
class FaultConfig:
    enabled: bool
    delay: Optional[str] = None
    status: Optional[int] = None
    error_rate: Optional[float] = None


@dataclass
class MocklyServerOptions:
    scenarios: list[Scenario] = field(default_factory=list)
    # Mock pack references (the ``ref`` of a ``packs:`` entry) or PackEntry
    # objects (with port_offset, path_prefix and allow), appended to the
    # config (generated or inline) as a top-level ``packs:`` block. A pack's
    # mocks are served on the ports the pack declares plus its port_offset
    # (see ``exposed_ports``). An inline config with a ``packs:`` block of
    # its own can't be combined with this: list every pack in one place.
    packs: list[Union[str, PackEntry]] = field(default_factory=list)
    # Host path of the project's mockly.lock, copied to /config/mockly.lock
    # (next to the config) so the versions it pins are used. Starting fails
    # when the file does not exist.
    lock_file: Optional[str] = None
    # Pass --frozen-lockfile / --offline to `mockly start`.
    frozen_lockfile: bool = False
    offline: bool = False
    # Pass --deny-yanked: fail instead of warning when a pack version in use
    # was yanked. Can't be combined with offline.
    deny_yanked: bool = False
    # Registry host ("host[:port]") -> bearer token, set as
    # MOCKLY_REGISTRY_TOKEN_<HOST> in the container's environment. Left out
    # of repr() so the tokens don't end up in logs.
    registry_tokens: dict[str, str] = field(default_factory=dict, repr=False)
    # Host directory mounted as the pack cache (MOCKLY_CACHE_DIR=/cache). The
    # container runs as UID 65532, which must be able to write to it for
    # downloads and --frozen-lockfile.
    cache_dir: Optional[str] = None
    # More container ports to expose, e.g. those a pack's own servers use:
    # the port the pack declares plus its entry's port_offset (a pack on 8080
    # with port_offset=100 needs 8180).
    exposed_ports: list[int] = field(default_factory=list)
