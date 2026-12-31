"""PackEntry validation and rendering, and pack_id."""

import pytest

from mockly_driver import PackEntry, pack_id, validate_pack_entry
from mockly_driver._pack import pack_yaml

# The cases of mockly's own reference tests (internal/pack/ref_test.go) that decide the id.
PACK_ID_CASES = [
    ("payments-team/payments-api", "mockly-packs.dever.dk/payments-team/payments-api"),
    ("payments-team/payments-api:2.3.0", "mockly-packs.dever.dk/payments-team/payments-api"),
    (
        "mockly-registry.acme.internal/payments-team/payments-api:^2.3.0",
        "mockly-registry.acme.internal/payments-team/payments-api",
    ),
    ("localhost:5000/ns/name:1.0.0", "localhost:5000/ns/name"),
    ("localhost/ns/name", "localhost/ns/name"),
    ("acme.example/a/b:~1.4.0", "acme.example/a/b"),
    ("a.io/ns/name:latest", "a.io/ns/name"),
    ("a.io/ns/name:1.2.3-rc.1", "a.io/ns/name"),
    ("a.io/my.ns/my-name_v2", "a.io/my.ns/my-name_v2"),
    ("[::1]:5000/ns/name:1.0.0", "[::1]:5000/ns/name"),
    ("  acme/api:^1.0.0  ", "mockly-packs.dever.dk/acme/api"),
    ("[::1]/ns/n", "[::1]/ns/n"),
    ("a/b#frag", "mockly-packs.dever.dk/a/b"),
    ("A.Example.COM/ns/name:1.0.0", "A.Example.COM/ns/name"),
]
PACK_ID_ERRORS = [
    "", "   ", "just-a-name", "a.io/too/many/segments", "a.io/ns/name:",
    "a.io/UPPER/name", "a.io/ns/Name", "a.io/ns/-bad", "a.io/ns/bad-", "acme/api\n:1.0.0",
]


@pytest.mark.parametrize("ref,want", PACK_ID_CASES)
def test_pack_id(ref, want, monkeypatch):
    monkeypatch.delenv("MOCKLY_DEFAULT_REGISTRY_HOST", raising=False)
    assert pack_id(ref) == want


@pytest.mark.parametrize("ref", PACK_ID_ERRORS)
def test_pack_id_rejects(ref):
    with pytest.raises(ValueError):
        pack_id(ref)


def test_pack_id_default_host_override(monkeypatch):
    monkeypatch.setenv("MOCKLY_DEFAULT_REGISTRY_HOST", " my.internal.registry ")
    assert pack_id("team/api:1.0.0") == "my.internal.registry/team/api"
    assert pack_id("other.host/team/api:1.0.0") == "other.host/team/api"
    assert pack_id("team/api", default_host="packs.acme.internal") == "packs.acme.internal/team/api"


@pytest.mark.parametrize(
    "entry,want",
    [
        (PackEntry(" "), "ref must not be empty"),
        (PackEntry("a/b", port_offset=-1), "port_offset -1 is out of range"),
        (PackEntry("a/b", port_offset=65535), "port_offset 65535 is out of range"),
        (PackEntry("a/b", port_offset=True), "out of range"),
        (PackEntry("a/b", path_prefix="orders"), "path_prefix"),
        (PackEntry("a/b", path_prefix="/orders/"), "path_prefix"),
        (PackEntry("a/b", path_prefix="/a//b"), "path_prefix"),
        (PackEntry("a/b", path_prefix="/a/.."), "path_prefix"),
        (PackEntry("a/b", path_prefix="/{id}"), "path_prefix"),
        (PackEntry("a/b", path_prefix="/orders\n"), "path_prefix"),
        (PackEntry("a/b", allow=("webhook",)), "unknown capability 'webhook'"),
        (PackEntry("a/b", allow="webhooks"), "not a string"),
        (PackEntry("a/b", allow=("local-network",)), "needs"),
    ],
)
def test_invalid_entries(entry, want):
    with pytest.raises(ValueError, match=want.replace("(", r"\(").replace(")", r"\)")):
        validate_pack_entry(entry)


def test_valid_edges():
    validate_pack_entry(
        PackEntry("a/b", port_offset=65534, path_prefix="/api/v2.1~x_y-z", allow=["snmp-traps", "local-network", "global-faults"])
    )
    validate_pack_entry("a/b")
    validate_pack_entry(PackEntry("a/b", allow=("webhooks", "webhooks")))  # duplicates are fine, as in mockly


def test_pack_yaml():
    assert pack_yaml([]) == ""
    assert pack_yaml(["a/plain:1.0.0", PackEntry('team/o"neil', port_offset=100, path_prefix="/hooks", allow=("webhooks", "local-network"))]) == (
        'packs:\n  - ref: "a/plain:1.0.0"\n  - ref: "team/o\\"neil"\n'
        '    path_prefix: "/hooks"\n    port_offset: 100\n    allow: ["webhooks", "local-network"]\n'
    )
