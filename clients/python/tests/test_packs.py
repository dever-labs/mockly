"""Starting the driver with mock packs, against a fake mockly (clients/fake-mockly, see conftest.py).

The fake records how it was started to record.json beside itself, writes the
content of write-lock (if any) as the new mockly.lock, and serves
/api/protocols.
"""

import json
import os
import re
import subprocess
import time

import pytest

from mockly_driver import MocklyServer, PackEntry, registry_token_env_var


@pytest.fixture
def fake(fake_dir):
    tmp_path = fake_dir
    servers = []

    class Fake:
        dir = tmp_path

        def start(self, **kwargs):
            server = MocklyServer.create(**kwargs)
            servers.append(server)
            return server

        def record(self):
            rec = json.loads((tmp_path / "record.json").read_text())
            # Text files written on Windows (the driver's config, the locks
            # these tests write) have CRLF line endings; compare them as LF.
            for key in ("config", "lock_before"):
                if rec[key] is not None:
                    rec[key] = rec[key].replace("\r\n", "\n")
            return rec

    yield Fake()
    for s in servers:
        s.stop()


def test_packs_are_written_to_the_config(fake):
    fake.start(packs=["localhost:5000/acme/pay:^1.0.0", "team/o\"neil"])
    rec = fake.record()
    assert 'packs:\n  - ref: "localhost:5000/acme/pay:^1.0.0"\n  - ref: "team/o\\"neil"\n' in rec["config"]
    assert "--frozen-lockfile" not in rec["args"]
    assert "--offline" not in rec["args"]
    assert "--deny-yanked" not in rec["args"]


def test_pack_entries_are_written_to_the_config(fake):
    fake.start(packs=["a/plain:1.0.0", PackEntry("localhost:5000/acme/hooks:1.0.0", port_offset=100, path_prefix="/hooks", allow=("webhooks",))])
    assert (
        'packs:\n  - ref: "a/plain:1.0.0"\n  - ref: "localhost:5000/acme/hooks:1.0.0"\n'
        '    path_prefix: "/hooks"\n    port_offset: 100\n    allow: ["webhooks"]\n'
    ) in fake.record()["config"]


def test_invalid_pack_entry_is_rejected_before_starting(fake):
    with pytest.raises(ValueError, match="port_offset 70000"):
        fake.start(packs=[PackEntry("a/b", port_offset=70000)])
    assert not (fake.dir / "record.json").exists()


def test_no_packs_block_without_packs(fake):
    fake.start()
    assert "packs:" not in fake.record()["config"]


def test_frozen_lockfile_and_offline_flags(fake):
    fake.start(packs=["a/b:1.0.0"], frozen_lockfile=True, offline=True)
    args = fake.record()["args"]
    assert "--frozen-lockfile" in args and "--offline" in args and "--deny-yanked" not in args


def test_deny_yanked_flag(fake):
    fake.start(packs=["a/b:1.0.0"], deny_yanked=True)
    assert "--deny-yanked" in fake.record()["args"]


def test_deny_yanked_with_offline_is_rejected_before_starting(fake):
    with pytest.raises(ValueError, match="can't be combined with offline"):
        fake.start(packs=["a/b:1.0.0"], offline=True, deny_yanked=True)
    assert not (fake.dir / "record.json").exists()
    with pytest.raises(ValueError, match="can't be combined with offline"):
        MocklyServer.ensure(offline=True, deny_yanked=True)


def test_startup_timeout_fails_after_one_attempt(fake, monkeypatch):
    (fake.dir / "hang").write_text("")
    started = []
    real_popen = subprocess.Popen

    def popen(*args, **kwargs):
        started.append(real_popen(*args, **kwargs))
        return started[-1]

    monkeypatch.setattr(subprocess, "Popen", popen)
    t = time.monotonic()
    with pytest.raises(TimeoutError, match="within 200ms"):
        fake.start(startup_timeout_ms=200)
    assert time.monotonic() - t < 5
    assert len(started) == 1
    assert started[0].returncode is not None  # killed and reaped


@pytest.mark.parametrize("ms", [0, -1, float("nan")])
def test_non_positive_startup_timeout_is_rejected(fake, ms):
    with pytest.raises(ValueError, match="startup_timeout_ms must be positive"):
        fake.start(startup_timeout_ms=ms)
    assert not (fake.dir / "record.json").exists()


def test_missing_lock_file_fails_fast_without_update_lock(fake):
    lock = fake.dir / "missing.lock"
    with pytest.raises(ValueError, match=re.escape(f"lock_file {lock} does not exist")):
        fake.start(packs=["a/b:1.0.0"], lock_file=lock)
    assert not (fake.dir / "record.json").exists()


def test_update_lock_without_lock_file_is_rejected(fake):
    with pytest.raises(ValueError, match="update_lock needs a lock_file"):
        fake.start(packs=["a/b:1.0.0"], update_lock=True)


def test_lock_is_copied_in_and_not_written_back_by_default(fake):
    lock = fake.dir / "project.lock"
    lock.write_text("version: 1\nend: true\n")
    (fake.dir / "write-lock").write_text("version: 1\nchanged\nend: true\n")
    fake.start(packs=["a/b:1.0.0"], lock_file=lock)
    assert fake.record()["lock_before"] == "version: 1\nend: true\n"
    assert lock.read_text() == "version: 1\nend: true\n"


def test_update_lock_writes_the_new_lock_back(fake):
    lock = fake.dir / "project.lock"  # does not exist yet
    (fake.dir / "write-lock").write_text("version: 1\nnew\nend: true\n")
    fake.start(packs=["a/b:1.0.0"], lock_file=str(lock), update_lock=True)
    assert fake.record()["lock_before"] is None
    assert lock.read_text() == "version: 1\nnew\nend: true\n"


def test_config_dir_is_removed_on_stop(fake):
    server = fake.start()
    cfg = fake.record()["args"][2]
    assert os.path.basename(cfg) == "mockly.yaml"
    server.stop()
    assert not os.path.exists(os.path.dirname(cfg))


def test_registry_tokens_reach_the_process_only(fake):
    fake.start(registry_tokens={"localhost:5055": "tok-a", "mockly-packs.dever.dk": "tok-b"})
    rec = fake.record()
    assert rec["token_env"] == {
        "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055": "tok-a",
        "MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK": "tok-b",
    }
    assert "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055" not in os.environ
    assert "tok-" not in " ".join(rec["args"]) + rec["config"]


def test_exit_during_startup_fails_fast_without_the_token(fake):
    (fake.dir / "fail").write_text("Error: pack: mockly.lock is missing")
    with pytest.raises(RuntimeError) as exc:
        fake.start(packs=["a/b:1.0.0"], frozen_lockfile=True, registry_tokens={"localhost:5055": "s3cr3t"})
    assert "mockly.lock is missing" in str(exc.value)
    assert "s3cr3t" not in str(exc.value)


def test_invalid_registry_host_names_host_not_token(fake):
    with pytest.raises(ValueError) as exc:
        MocklyServer.create(registry_tokens={"bad host": "s3cr3t"})
    assert "bad host" in str(exc.value)
    assert "s3cr3t" not in str(exc.value)


@pytest.mark.parametrize(
    "host,want",
    [
        ("mockly-packs.dever.dk", "MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK"),
        ("mockly-registry.acme.internal:5000", "MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL___5000"),
        ("localhost:5055", "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"),
        ("LocalHost.:05055", "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"),
        ("packs-acme.com", "MOCKLY_REGISTRY_TOKEN_PACKS__ACME_COM"),
        ("127.0.0.1:5000", "MOCKLY_REGISTRY_TOKEN_127_0_0_1___5000"),
        ("[::1]:5000", "MOCKLY_REGISTRY_TOKEN__00000000000000000000000000000001___5000"),
    ],
)
def test_registry_token_env_var(host, want):
    assert registry_token_env_var(host) == want


@pytest.mark.parametrize("host", ["", "bad host", "-x.com", "x.com:", "x.com:0", "x.com:70000", "[::1", "[1.2.3.4]", "a_b.com"])
def test_registry_token_env_var_rejects(host):
    with pytest.raises(ValueError):
        registry_token_env_var(host)
