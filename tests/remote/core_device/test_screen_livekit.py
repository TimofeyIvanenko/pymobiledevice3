import asyncio
import contextlib
import json
import os
from pathlib import Path
from typing import Optional

import pytest

from pymobiledevice3.exceptions import ConnectionTerminatedError
from pymobiledevice3.remote.core_device.screen_stream import ScreenStreamServer
from pymobiledevice3.services import screen_livekit
from pymobiledevice3.services.screen_livekit import ScreenLiveKitOptions, run_source_session

HELPER = """#!/usr/bin/env python3
import json
import os
import sys
import time
from pathlib import Path

marker = Path(os.environ["PMD3_TEST_LOG"])
certificate = os.environ.get("PYMOBILEDEVICE3_LIVEKIT_SOURCE_CA")
record = {"pid": os.getpid(), "args": sys.argv[1:], "password": os.environ.get("PYMOBILEDEVICE3_LIVEKIT_SOURCE_PASSWORD"),
          "certificate": Path(certificate).read_text() if certificate else None,
          "certificate_file": certificate}
with marker.open("a") as output:
    output.write(json.dumps(record) + "\\n")
if os.environ.get("PMD3_TEST_EXIT_ONCE") and len(marker.read_text().splitlines()) == 1:
    sys.exit(17)
while True:
    time.sleep(1)
"""

LIVEKIT_URL = "wss://livekit.example"


class FakeSource(ScreenStreamServer):
    def __init__(self, ready=True):
        self.http_ready = asyncio.Event()
        self.http_address = ("127.0.0.1", 8080)
        self.https_certificate = b"test-public-certificate"
        self.started = asyncio.Event()
        self.release = asyncio.Event()
        self.make_ready = ready
        self.closed = False
        self.failure: Optional[Exception] = None

    async def serve(self, *, stop_event=None):
        self.started.set()
        if self.make_ready:
            self.http_ready.set()
        try:
            await self.release.wait()
            if self.failure is not None:
                raise self.failure
        finally:
            self.closed = True


class GracefulSource(FakeSource):
    async def serve(self, *, stop_event: Optional[asyncio.Event] = None) -> None:
        assert stop_event is not None
        self.http_ready.set()
        await stop_event.wait()
        await asyncio.sleep(0.02)
        self.closed = True


def helper_file(tmp_path):
    executable = tmp_path / "publisher"
    executable.write_text(HELPER)
    executable.chmod(0o755)
    return executable


async def wait_records(marker, count=1):
    deadline = asyncio.get_running_loop().time() + 10
    while asyncio.get_running_loop().time() < deadline:
        if marker.exists():
            lines = marker.read_text().splitlines()
            if len(lines) >= count:
                return [json.loads(line) for line in lines]
        await asyncio.sleep(0.01)
    raise AssertionError("publisher did not start")


def process_is_alive(pid):
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    return True


@pytest.mark.skipif(os.name == "nt", reason="executable script fixture is POSIX")
async def test_session_stops_child_and_removes_public_certificate(tmp_path, monkeypatch):
    marker = tmp_path / "processes.jsonl"
    monkeypatch.setenv("PMD3_TEST_LOG", str(marker))
    server = FakeSource()
    token_file = tmp_path / "publisher.jwt"
    token_file.write_text("test-publisher-jwt")
    options = ScreenLiveKitOptions(
        LIVEKIT_URL, token_file, helper_file(tmp_path), password="source-test-password", https=True
    )
    task = asyncio.create_task(run_source_session(server, options, asyncio.Event()))
    records = await wait_records(marker)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    record = records[0]
    assert record["args"] == [
        "-livekit-url",
        LIVEKIT_URL,
        "-token-file",
        str(token_file),
        "-source",
        "https://127.0.0.1:8080",
    ]
    assert record["password"] == "source-test-password"
    assert record["certificate"] == "test-public-certificate"
    assert "source-test-password" not in record["args"]
    assert not Path(record["certificate_file"]).exists()
    assert not process_is_alive(record["pid"])
    assert server.closed


async def test_cancel_before_listener_readiness_does_not_launch_child(tmp_path):
    server = FakeSource(ready=False)
    options = ScreenLiveKitOptions(LIVEKIT_URL, tmp_path / "publisher.jwt", tmp_path / "must-not-be-started")
    task = asyncio.create_task(run_source_session(server, options, asyncio.Event()))
    await server.started.wait()
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    assert server.closed


@pytest.mark.skipif(os.name == "nt", reason="executable script fixture is POSIX")
async def test_child_restart_preserves_running_source_and_clears_ambient_auth(tmp_path, monkeypatch):
    marker = tmp_path / "processes.jsonl"
    monkeypatch.setenv("PMD3_TEST_LOG", str(marker))
    monkeypatch.setenv("PMD3_TEST_EXIT_ONCE", "1")
    monkeypatch.setenv("PYMOBILEDEVICE3_LIVEKIT_SOURCE_PASSWORD", "must-not-leak-into-another-source")
    monkeypatch.setenv("PYMOBILEDEVICE3_LIVEKIT_SOURCE_CA", "/must-not-be-used.pem")
    monkeypatch.setattr(screen_livekit, "RESTART_DELAY", 0.01)
    server = FakeSource()
    task = asyncio.create_task(
        run_source_session(
            server, ScreenLiveKitOptions(LIVEKIT_URL, tmp_path / "publisher.jwt", helper_file(tmp_path)), asyncio.Event()
        )
    )
    records = []
    try:
        records = await wait_records(marker, 2)
        assert not server.closed
        assert all(record["password"] is None and record["certificate"] is None for record in records)
    finally:
        task.cancel()
        with contextlib.suppress(asyncio.CancelledError):
            await task
    assert all(not process_is_alive(record["pid"]) for record in records)


@pytest.mark.skipif(os.name == "nt", reason="executable script fixture is POSIX")
async def test_device_disconnect_propagates_for_global_reconnect_and_reaps_child(tmp_path, monkeypatch):
    marker = tmp_path / "processes.jsonl"
    monkeypatch.setenv("PMD3_TEST_LOG", str(marker))
    server = FakeSource()
    task = asyncio.create_task(
        run_source_session(
            server, ScreenLiveKitOptions(LIVEKIT_URL, tmp_path / "publisher.jwt", helper_file(tmp_path)), asyncio.Event()
        )
    )
    records = await wait_records(marker)
    server.failure = ConnectionTerminatedError("The device disconnected.")
    server.release.set()
    with pytest.raises(ConnectionTerminatedError):
        await task
    assert not process_is_alive(records[0]["pid"])


@pytest.mark.skipif(os.name == "nt", reason="executable script fixture is POSIX")
async def test_cooperative_stop_finishes_source_cleanup_before_cancelling_tasks(tmp_path, monkeypatch):
    marker = tmp_path / "processes.jsonl"
    monkeypatch.setenv("PMD3_TEST_LOG", str(marker))
    server = GracefulSource()
    stop = asyncio.Event()
    task = asyncio.create_task(
        run_source_session(server, ScreenLiveKitOptions(LIVEKIT_URL, tmp_path / "publisher.jwt", helper_file(tmp_path)), stop)
    )
    records = await wait_records(marker)
    stop.set()
    await asyncio.wait_for(task, 5)
    assert server.closed
    assert not process_is_alive(records[0]["pid"])
