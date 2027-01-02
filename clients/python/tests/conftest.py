"""Shared test helpers: the fake mockly and the CI rule for tests that need a
binary.

The fake is clients/fake-mockly, a Go stand-in for the mockly binary shared by
every SDK's tests (see its main.go for the files beside it that drive it). It
is MOCKLY_FAKE_BINARY when set, else built with ``go build`` once per test
session.
"""

import os
import shutil
import subprocess
import sys
from pathlib import Path

import pytest

EXE = ".exe" if sys.platform == "win32" else ""
FAKE_SOURCE = Path(__file__).resolve().parents[2] / "fake-mockly"


def on_ci() -> bool:
    return os.environ.get("CI", "").lower() == "true"


def skip_or_fail(reason: str) -> None:
    """Skips locally, but fails on CI (CI=true, as GitHub Actions sets): there
    a test that cannot run is a failure, not a silent pass."""
    if on_ci():
        pytest.fail(reason + " (required on CI)", pytrace=False)
    pytest.skip(reason)


@pytest.fixture(scope="session")
def fake_mockly_binary(tmp_path_factory) -> Path:
    prebuilt = os.environ.get("MOCKLY_FAKE_BINARY")
    if prebuilt:
        return Path(prebuilt)
    go = shutil.which("go")
    if go is None:
        skip_or_fail("the fake mockly needs Go to build (or set MOCKLY_FAKE_BINARY)")
    out = tmp_path_factory.mktemp("fake-mockly") / ("fake-mockly" + EXE)
    result = subprocess.run([go, "build", "-o", str(out), "."], cwd=FAKE_SOURCE, capture_output=True, text=True)
    if result.returncode != 0:
        pytest.fail("go build of the fake mockly failed:\n" + result.stdout + result.stderr, pytrace=False)
    return out


@pytest.fixture
def fake_dir(fake_mockly_binary, tmp_path, monkeypatch) -> Path:
    """A directory holding a copy of the fake as mockly[.exe], set as
    MOCKLY_BINARY_PATH; the files that drive it go beside it."""
    binary = tmp_path / ("mockly" + EXE)
    shutil.copyfile(fake_mockly_binary, binary)
    binary.chmod(0o755)
    monkeypatch.setenv("MOCKLY_BINARY_PATH", str(binary))
    return tmp_path

