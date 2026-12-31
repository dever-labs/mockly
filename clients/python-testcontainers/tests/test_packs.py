from pathlib import Path

import pytest

from mockly_testcontainers import MocklyContainer, MocklyServerOptions, registry_token_env_var
from mockly_testcontainers.container import (
    CONTAINER_CACHE_DIR,
    CONTAINER_CONFIG_PATH,
    CONTAINER_LOCK_PATH,
    DEFAULT_CONFIG,
)


def configured(container: MocklyContainer) -> str:
    container._configure()
    return Path(container._config_host_path).read_text()


def test_packs_are_appended_to_the_generated_config():
    c = MocklyContainer().with_options(MocklyServerOptions(packs=["localhost:5000/acme/pay:^1.0.0"]))
    try:
        assert configured(c) == DEFAULT_CONFIG + 'packs:\n  - ref: "localhost:5000/acme/pay:^1.0.0"\n'
        assert c._command == f"start -c {CONTAINER_CONFIG_PATH}"
        assert not any(k.startswith("MOCKLY_") for k in c.env)
    finally:
        c._cleanup_config_file()


def test_packs_are_appended_to_an_inline_config():
    c = MocklyContainer().with_options(MocklyServerOptions(packs=["a/b:1.0.0"])).with_inline_config("protocols: {}")
    try:
        assert configured(c) == 'protocols: {}\npacks:\n  - ref: "a/b:1.0.0"\n'
    finally:
        c._cleanup_config_file()


def test_packs_with_an_inline_config_that_has_packs_are_rejected():
    c = MocklyContainer().with_options(MocklyServerOptions(packs=["a/b:1.0.0"]))
    c.with_inline_config("protocols: {}\npacks:\n  - ref: x/y:1.0.0\n")
    with pytest.raises(ValueError, match="already has a top-level packs: block"):
        c._configure()
    c._cleanup_config_file()


def test_an_inline_config_with_packs_alone_is_kept():
    yaml = "packs:\n  - ref: x/y:1.0.0\n"
    c = MocklyContainer().with_inline_config(yaml)
    try:
        assert configured(c) == yaml
    finally:
        c._cleanup_config_file()


def test_missing_lock_file_fails_at_start(tmp_path):
    lock = tmp_path / "missing.lock"
    c = MocklyContainer().with_options(MocklyServerOptions(packs=["a/b:1.0.0"], lock_file=str(lock)))
    with pytest.raises(ValueError, match=f"lock_file {lock} does not exist"):
        c._configure()
    assert c._config_host_path is None


def test_flags_lock_tokens_cache_and_ports(tmp_path):
    lock = tmp_path / "mockly.lock"
    lock.write_text("version: 1\nend: true\n")
    c = MocklyContainer().with_options(MocklyServerOptions(
        packs=["a/b:1.0.0"],
        lock_file=str(lock),
        frozen_lockfile=True,
        offline=True,
        registry_tokens={"localhost:5055": "tok"},
        cache_dir=str(tmp_path / "cache"),
        exposed_ports=[8080],
    ))
    try:
        config = configured(c)
        assert c._command == f"start -c {CONTAINER_CONFIG_PATH} --frozen-lockfile --offline"
        assert c.env["MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"] == "tok"
        assert c.env["MOCKLY_CACHE_DIR"] == CONTAINER_CACHE_DIR
        assert c.volumes[str(tmp_path / "cache")] == {"bind": CONTAINER_CACHE_DIR, "mode": "rw"}
        assert "8080" in {str(p) for p in c.ports}
        assert (b"version: 1\nend: true\n", CONTAINER_LOCK_PATH, 0o644) in c._transferable_specs
        assert "tok" not in config and "tok" not in c._command
    finally:
        c._cleanup_config_file()


def test_deny_yanked_flag():
    c = MocklyContainer().with_options(MocklyServerOptions(deny_yanked=True))
    try:
        configured(c)
        assert c._command == f"start -c {CONTAINER_CONFIG_PATH} --deny-yanked"
    finally:
        c._cleanup_config_file()


def test_deny_yanked_with_offline_is_rejected():
    with pytest.raises(ValueError, match="can't be combined with offline"):
        MocklyContainer().with_options(MocklyServerOptions(offline=True, deny_yanked=True))
    opts = MocklyServerOptions(offline=True)
    c = MocklyContainer().with_options(opts)
    opts.deny_yanked = True  # set after with_options: still caught at start
    with pytest.raises(ValueError, match="can't be combined with offline"):
        c._configure()


def test_options_repr_hides_registry_tokens():
    text = repr(MocklyServerOptions(packs=["a/b:1.0.0"], registry_tokens={"localhost:5055": "s3cr3t"}))
    assert "a/b:1.0.0" in text and "s3cr3t" not in text and "registry_tokens" not in text


def test_invalid_registry_host_names_host_not_token():
    with pytest.raises(ValueError) as exc:
        MocklyContainer().with_options(MocklyServerOptions(registry_tokens={"bad host": "s3cr3t"}))
    assert "bad host" in str(exc.value) and "s3cr3t" not in str(exc.value)


def test_registry_token_env_var_matches_mockly():
    assert registry_token_env_var("mockly-registry.acme.internal:5000") == \
        "MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL___5000"
    assert registry_token_env_var("[::1]") == "MOCKLY_REGISTRY_TOKEN__00000000000000000000000000000001"
