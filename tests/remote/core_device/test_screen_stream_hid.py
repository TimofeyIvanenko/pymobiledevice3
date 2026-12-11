import asyncio
import contextlib
import json
import os
import socket
import tempfile
import time
from pathlib import Path
from unittest.mock import AsyncMock, call

import httpx
import pytest

from pymobiledevice3.remote.core_device import screen_stream
from pymobiledevice3.remote.core_device.display_service import DisplayService
from pymobiledevice3.remote.core_device.hid_service import TOUCHSCREEN_STATE_CONTACT, TOUCHSCREEN_STATE_RELEASE
from pymobiledevice3.remote.core_device.screen_stream import ScreenStreamServer
from pymobiledevice3.remote.remote_service_discovery import RemoteServiceDiscoveryService


@pytest.mark.asyncio
async def test_http_hid_backpressure_reserves_touch_release(monkeypatch):
    server = ScreenStreamServer(RemoteServiceDiscoveryService(("127.0.0.1", 0)))
    first_contact = {"type": "contact", "x": 10, "y": 20}
    button_press = {"name": "home", "state": "press"}
    last_sample = {"type": "contact", "x": 50, "y": 60}
    release = {"type": "release", "x": 70, "y": 80}
    dispatch_paused = asyncio.Event()
    resume_dispatch = asyncio.Event()
    final_release = asyncio.Event()
    delivered = []

    async def handle_touch(body: bytes):
        payload = json.loads(body)
        if payload == first_contact:
            dispatch_paused.set()
            await resume_dispatch.wait()
        delivered.append(payload)
        if payload == release:
            final_release.set()
        return 200, b"ok"

    async def handle_completion(body: bytes):
        delivered.append(json.loads(body))
        return 200, b"ok"

    monkeypatch.setattr(server, "_handle_touch", handle_touch)
    monkeypatch.setattr(server, "_handle_button", handle_completion)
    monkeypatch.setattr(server, "_handle_key", handle_completion)
    listener = await asyncio.start_server(server._handle_http, "127.0.0.1", 0)
    port = listener.sockets[0].getsockname()[1]
    worker = asyncio.create_task(server._hid_worker())
    try:
        async with listener, httpx.AsyncClient(base_url=f"http://127.0.0.1:{port}", trust_env=False) as client:
            assert (await client.post("/touch", json=first_contact)).status_code == 200
            await asyncio.wait_for(dispatch_paused.wait(), 5)
            admitted = 0
            for _ in range(100):
                reply = await client.post("/button", json=button_press)
                if reply.status_code == 200:
                    admitted += 1
                else:
                    assert reply.status_code == 429
            assert 0 < admitted == server._hid_queue.qsize() < server._hid_queue.maxsize
            assert (await client.post("/touch", json=last_sample)).status_code == 429

            button_up = {"name": "lock", "state": "up"}
            keys_up = {"usages": []}
            assert (await client.post("/button", json=button_up)).status_code == 200
            assert (await client.post("/key", json=keys_up)).status_code == 200
            queued_completions = [button_up, keys_up]
            for _ in range(server._hid_queue.maxsize - server._hid_queue.qsize() - 1):
                assert (await client.post("/button", json=button_up)).status_code == 200
                queued_completions.append(button_up)
            assert (await client.post("/button", json=button_up)).status_code == 429
            assert (await client.post("/touch", json=release)).status_code == 200
            assert server._hid_queue.full()
            assert (await client.post("/touch", json=release)).status_code == 429

            resume_dispatch.set()
            await asyncio.wait_for(final_release.wait(), 5)
            assert delivered == [first_contact, *([button_press] * admitted), *queued_completions, release]
            assert server._hid_queue.empty()
    finally:
        worker.cancel()
        with contextlib.suppress(asyncio.CancelledError):
            await worker


@pytest.fixture
def control_dir():
    # macOS limits Unix socket paths to 104 bytes. Its default pytest temp
    # directory starts under a long per-user path.
    with tempfile.TemporaryDirectory(prefix="pmd3-hid-", dir="/tmp") as directory:
        yield Path(directory)


@pytest.fixture
def device_source(monkeypatch, control_dir):
    async def no_device(*args, **kwargs):
        pass

    monkeypatch.setattr(ScreenStreamServer, "_resolve_display", no_device)
    monkeypatch.setattr(ScreenStreamServer, "_eager_stream_start", no_device)
    monkeypatch.setattr(DisplayService, "stop_all_streams", no_device)

    rsd = RemoteServiceDiscoveryService(("127.0.0.1", 0))
    rsd.udid = "TEST-IPHONE"
    rsd.peer_info = {"Properties": {"OSVersion": "27.0"}, "Services": {DisplayService.SERVICE_NAME: {"Port": "1024"}}}
    return ScreenStreamServer(rsd, http_port=0, control_socket_dir=control_dir)


@pytest.mark.skipif(os.name != "posix", reason="private control sockets require POSIX")
@pytest.mark.asyncio
async def test_local_hid_routes_bind_to_the_connected_device(device_source, control_dir, monkeypatch):
    server = device_source
    competing_server = ScreenStreamServer(server._rsd, http_port=0, control_socket_dir=control_dir)
    command = {"type": "tap", "x": 50, "y": 60}
    delivered = asyncio.Future()

    async def handle_touch(body):
        delivered.set_result(json.loads(body))
        return 200, b"ok"

    monkeypatch.setattr(server, "_handle_touch", handle_touch)
    socket_path = control_dir / "test-iphone.sock"
    stop = asyncio.Event()
    serving = asyncio.create_task(server.serve(stop_event=stop))
    try:
        await asyncio.wait_for(server.http_ready.wait(), 5)
        assert socket_path.is_socket()
        with pytest.raises(BlockingIOError):
            await competing_server.serve(stop_event=stop)

        host, port = server.http_address
        async with httpx.AsyncClient(base_url=f"http://{host}:{port}", trust_env=False) as tcp:
            assert (await tcp.post("/touch", json=command)).status_code == 403
            assert not delivered.done()
        async with httpx.AsyncClient(
            base_url="http://localhost", transport=httpx.AsyncHTTPTransport(uds=str(socket_path))
        ) as unix_client:
            assert (await unix_client.post("/touch", json=command)).status_code == 200
            assert await asyncio.wait_for(delivered, 5) == command
        assert competing_server._hid_queue.empty()
    finally:
        stop.set()
        await asyncio.wait_for(serving, 5)
    assert not socket_path.exists()
    await asyncio.wait_for(competing_server.serve(stop_event=stop), 5)
    assert not socket_path.exists()


@pytest.mark.skipif(os.name != "posix", reason="private control sockets require POSIX")
@pytest.mark.asyncio
@pytest.mark.parametrize("failed_step", ["preflight", "tcp_bind", "unix_bind", "start"])
async def test_failed_source_start_closes_listeners_and_accepted_peers(
    device_source, control_dir, failed_step, monkeypatch
):
    tcp_listeners: list[asyncio.Server] = []
    peers: list[tuple[asyncio.StreamReader, asyncio.StreamWriter]] = []
    obstruction = None
    socket_path = control_dir / "test-iphone.sock"
    media = []

    async def record_preflight():
        media.append("preflight")

    async def close_video():
        media.append("video closed")

    async def close_audio():
        media.append("audio closed")

    monkeypatch.setattr(device_source, "_eager_stream_start", record_preflight)
    monkeypatch.setattr(device_source, "_stop_active_stream", close_video)
    monkeypatch.setattr(device_source, "_stop_audio_stream", close_audio)
    if failed_step == "preflight":

        async def failed_preflight():
            await record_preflight()
            assert socket_path.is_socket()
            with pytest.raises(ConnectionRefusedError):
                await asyncio.open_unix_connection(socket_path)
            raise OSError("device stream start failed")

        monkeypatch.setattr(device_source, "_eager_stream_start", failed_preflight)
    elif failed_step == "tcp_bind":
        obstruction = socket.socket()
        obstruction.bind(("127.0.0.1", 0))
        obstruction.listen()
        monkeypatch.setattr(device_source, "_http_port", obstruction.getsockname()[1])
    elif failed_step == "unix_bind":
        start_server = asyncio.start_server

        async def capture_listener(*args, **kwargs):
            listener = await start_server(*args, **kwargs)
            tcp_listeners.append(listener)
            return listener

        async def fail_unix_bind(*args, **kwargs):
            raise OSError("Unix socket bind failed")

        monkeypatch.setattr(asyncio, "start_server", capture_listener)
        monkeypatch.setattr(asyncio, "start_unix_server", fail_unix_bind)
    else:
        start_serving = asyncio.Server.start_serving

        async def fail_second_start(server):
            if not tcp_listeners:
                tcp_listeners.append(server)
                await start_serving(server)
                return
            host, port = tcp_listeners[0].sockets[0].getsockname()[:2]
            peers.append(await asyncio.open_connection(host, port))
            while not device_source._http_tasks:
                await asyncio.sleep(0)
            raise OSError("second listener failed to start")

        monkeypatch.setattr(asyncio.Server, "start_serving", fail_second_start)

    try:
        with pytest.raises(OSError):
            await asyncio.wait_for(device_source.serve(stop_event=asyncio.Event()), 5)
        assert not socket_path.exists()
        assert not device_source.http_ready.is_set()
        assert not device_source._http_tasks
        if failed_step in {"tcp_bind", "unix_bind"}:
            assert media == []
        else:
            assert media == ["preflight", "video closed", "audio closed"]
        if failed_step == "unix_bind":
            assert len(tcp_listeners) == 1 and not tcp_listeners[0].sockets
        if failed_step == "start":
            assert len(tcp_listeners) == 1 and not tcp_listeners[0].is_serving()
            assert len(peers) == 1
            assert await asyncio.wait_for(peers[0][0].read(1), 1) == b""
    finally:
        for _, writer in peers:
            writer.close()
            await writer.wait_closed()
        if obstruction is not None:
            obstruction.close()


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("name", "keys"),
    [
        ("app-switcher", [(12, 64, 1), (12, 64, 2)] * 2),
        ("control-center", [(12, 0x29D, 1), (7, 0x06, 1), (7, 0x06, 2), (12, 0x29D, 2)]),
        ("notifications", [(12, 0x29D, 1), (7, 0x11, 1), (7, 0x11, 2), (12, 0x29D, 2)]),
        ("screenshot", [(12, 0x65, 1), (12, 0x65, 2)]),
        ("keyboard", [(12, 0x01AE, 1), (12, 0x01AE, 2)]),
    ],
)
async def test_panel_shortcut_delivers_hid_sequence(device_source, monkeypatch, name, keys):
    indigo = AsyncMock()
    monkeypatch.setattr(device_source, "_ensure_indigo_locked", AsyncMock(return_value=indigo))
    assert await device_source._handle_button(json.dumps({"name": name, "state": "press"}).encode()) == (200, b"ok")
    assert indigo.send_button.await_args_list == [call(*event) for event in keys]


@pytest.mark.asyncio
async def test_failed_shortcut_releases_letter_and_globe(device_source, monkeypatch):
    indigo = AsyncMock()
    indigo.send_button.side_effect = [None, OSError("link lost"), None, None]
    monkeypatch.setattr(device_source, "_ensure_indigo_locked", AsyncMock(return_value=indigo))
    with pytest.raises(OSError, match="link lost"):
        await device_source._handle_button(b'{"name": "control-center"}')
    assert indigo.send_button.await_args_list[-2:] == [call(7, 6, 2), call(12, 0x29D, 2)]


@pytest.mark.asyncio
@pytest.mark.parametrize("stall", [False, True])
async def test_media_reset_waits_for_button_press_without_hanging(device_source, monkeypatch, stall):
    server = device_source
    sent = []
    first_down = asyncio.Event()

    class UniversalHID:
        def __init__(self, _rsd):
            pass

        async def connect(self):
            pass

        async def touchscreen_service_id(self, _display_id):
            return 5

        async def close(self):
            pass

    class IndigoHID:
        instances = 0

        def __init__(self, _rsd):
            IndigoHID.instances += 1
            self.instance = IndigoHID.instances

        async def connect(self):
            pass

        async def send_button(self, _page, _code, state):
            sent.append((self.instance, state))
            if self.instance == 1 and state == screen_stream.HID_BUTTON_STATE_DOWN:
                first_down.set()
                if stall:
                    await asyncio.Event().wait()

        async def close(self):
            sent.append((self.instance, "closed"))

    monkeypatch.setattr(screen_stream, "UniversalHIDServiceService", UniversalHID)
    monkeypatch.setattr(screen_stream, "IndigoHIDService", IndigoHID)
    if stall:
        monkeypatch.setattr(screen_stream, "_HID_BUTTON_TIMEOUT_SECONDS", 0.25)

    command = b'{"name":"home","state":"press"}'
    first = asyncio.create_task(server._handle_button(command))
    try:
        await asyncio.wait_for(first_down.wait(), 0.5)
        await asyncio.wait_for(server._stop_hid(), 0.75)
        if stall:
            with pytest.raises(asyncio.TimeoutError):
                await first
            assert sent == [(1, screen_stream.HID_BUTTON_STATE_DOWN), (1, "closed")]
        else:
            assert await first == (200, b"ok")
            assert sent == [
                (1, screen_stream.HID_BUTTON_STATE_DOWN),
                (1, screen_stream.HID_BUTTON_STATE_UP),
                (1, "closed"),
            ]
        assert await server._handle_button(command) == (200, b"ok")
        assert sent[-2:] == [(2, screen_stream.HID_BUTTON_STATE_DOWN), (2, screen_stream.HID_BUTTON_STATE_UP)]
    finally:
        first.cancel()
        await asyncio.gather(first, return_exceptions=True)
        await server._stop_hid()


@pytest.mark.skipif(os.name != "posix", reason="private control sockets require POSIX")
@pytest.mark.asyncio
@pytest.mark.parametrize("manual_release", [False, True])
async def test_idle_touch_ends_at_the_source_after_queued_input(
    device_source, control_dir, manual_release, monkeypatch
):
    idle = 0.04
    monkeypatch.setattr(screen_stream, "_HID_TOUCH_IDLE_SECONDS", idle)
    first_contact = asyncio.Event()
    finish_contact = asyncio.Event()
    released = asyncio.Event()
    sent = []

    class SimulatedHID:
        async def send_touchscreen(self, state, x, y, *, service_id):
            assert service_id == 5
            sent.append((state, x, y))
            if state == TOUCHSCREEN_STATE_CONTACT:
                first_contact.set()
                await finish_contact.wait()
            else:
                released.set()

        async def close(self):
            pass

    async def ensure_uhs():
        hid = SimulatedHID()
        device_source._touch_service_id = 5
        device_source._uhs = hid
        return hid, 5

    monkeypatch.setattr(device_source, "_ensure_uhs", ensure_uhs)
    stop = asyncio.Event()
    serving = asyncio.create_task(device_source.serve(stop_event=stop))
    try:
        await asyncio.wait_for(device_source.http_ready.wait(), 5)
        socket_path = control_dir / "test-iphone.sock"
        async with httpx.AsyncClient(
            base_url="http://localhost", transport=httpx.AsyncHTTPTransport(uds=str(socket_path))
        ) as client:
            assert (await client.post("/touch", json={"type": "contact", "x": 20, "y": 30})).status_code == 200
            await asyncio.wait_for(first_contact.wait(), 5)
            if manual_release:
                reply = await client.post("/touch", json={"type": "release", "x": 50, "y": 60})
                assert reply.status_code == 200
        # The owner no longer has a connection. Even when the native idle
        # deadline expires while HID is stalled, an accepted release goes first.
        await asyncio.sleep(idle * 2)
        assert sent == [(TOUCHSCREEN_STATE_CONTACT, 20, 30)]
        finish_contact.set()
        await asyncio.wait_for(released.wait(), 5)
        await asyncio.sleep(idle * 2)
        release_x, release_y = (50, 60) if manual_release else (20, 30)
        assert sent == [(TOUCHSCREEN_STATE_CONTACT, 20, 30), (TOUCHSCREEN_STATE_RELEASE, release_x, release_y)]
    finally:
        stop.set()
        finish_contact.set()
        await asyncio.wait_for(serving, 5)


@pytest.mark.asyncio
async def test_release_with_no_coordinates_uses_only_the_active_touch(tmp_path, monkeypatch):
    server = ScreenStreamServer(
        RemoteServiceDiscoveryService(("127.0.0.1", 0)),
        control_socket_dir=tmp_path,
    )
    events = []

    class HID:
        async def send_touchscreen(self, state, x, y, *, service_id):
            events.append((state, x, y, service_id))

    async def ensure_uhs():
        hid = HID()
        monkeypatch.setattr(server, "_uhs", hid)
        server._touch_service_id = 5
        return hid, 5

    monkeypatch.setattr(server, "_ensure_uhs", ensure_uhs)
    assert await server._handle_touch(b'{"type":"release"}') == (200, b"ok")
    assert not events
    assert await server._handle_touch(b'{"type":"contact","x":120,"y":42}') == (200, b"ok")
    assert await server._handle_touch(b'{"type":"release"}') == (200, b"ok")
    assert await server._handle_touch(b'{"type":"release"}') == (200, b"ok")
    assert events == [
        (TOUCHSCREEN_STATE_CONTACT, 120, 42, 5),
        (TOUCHSCREEN_STATE_RELEASE, 120, 42, 5),
    ]
    assert (await server._handle_touch(b'{"type":"release","x":120}'))[0] == 400


@pytest.mark.skipif(os.name != "posix", reason="private control sockets require POSIX")
@pytest.mark.asyncio
async def test_hid_services_open_on_demand_and_pace_second_connect(device_source, control_dir, monkeypatch):
    settle = 0.08
    monkeypatch.setattr(screen_stream, "_HID_CONNECT_SETTLE_SECONDS", settle)
    connect_times: dict[str, float] = {}
    button_done = asyncio.Event()
    touch_done = asyncio.Event()

    class FakeUHS:
        def __init__(self, _rsd):
            pass

        async def connect(self):
            connect_times["uhs"] = time.monotonic()

        async def touchscreen_service_id(self, _display_id):
            return 257

        async def send_touchscreen(self, state, x, y, *, service_id):
            assert service_id == 257
            if state == TOUCHSCREEN_STATE_CONTACT:
                touch_done.set()

        async def close(self):
            pass

    class FakeIndigo:
        def __init__(self, _rsd):
            pass

        async def connect(self):
            connect_times["indigo"] = time.monotonic()

        async def send_button(self, _page, _code, state):
            if state == screen_stream.HID_BUTTON_STATE_UP:
                button_done.set()

        async def close(self):
            pass

    monkeypatch.setattr(screen_stream, "UniversalHIDServiceService", FakeUHS)
    monkeypatch.setattr(screen_stream, "IndigoHIDService", FakeIndigo)

    stop = asyncio.Event()
    serving = asyncio.create_task(device_source.serve(stop_event=stop))
    try:
        await asyncio.wait_for(device_source.http_ready.wait(), 5)
        socket_path = control_dir / "test-iphone.sock"
        async with httpx.AsyncClient(
            base_url="http://localhost", transport=httpx.AsyncHTTPTransport(uds=str(socket_path))
        ) as client:
            # Startup cleanup release with no active touch must not open either HID service.
            assert (await client.post("/touch", json={"type": "release"})).status_code == 200
            while not device_source._hid_queue.empty():
                await asyncio.sleep(0.005)
            await asyncio.sleep(0.02)
            assert connect_times == {}

            # Pressing a button opens only Indigo, not UniversalHIDServiceService.
            assert (await client.post("/button", json={"name": "home", "state": "press"})).status_code == 200
            await asyncio.wait_for(button_done.wait(), 5)
            assert set(connect_times) == {"indigo"}

            # An immediate touch waits for Indigo's virtual HID attach settle window before opening UHS.
            assert (await client.post("/touch", json={"type": "contact", "x": 100, "y": 200})).status_code == 200
            await asyncio.wait_for(touch_done.wait(), 5)
            assert set(connect_times) == {"indigo", "uhs"}
            assert connect_times["uhs"] - connect_times["indigo"] >= settle * 0.8
    finally:
        stop.set()
        await asyncio.wait_for(serving, 5)


@pytest.mark.asyncio
async def test_touch_first_opens_only_uhs_and_paces_indigo(device_source, monkeypatch):
    settle = 0.08
    monkeypatch.setattr(screen_stream, "_HID_CONNECT_SETTLE_SECONDS", settle)
    connect_times: dict[str, float] = {}

    class FakeUHS:
        def __init__(self, _rsd):
            pass

        async def connect(self):
            connect_times["uhs"] = time.monotonic()

        async def touchscreen_service_id(self, _display_id):
            return 257

        async def send_touchscreen(self, state, x, y, *, service_id):
            pass

        async def close(self):
            pass

    class FakeIndigo:
        def __init__(self, _rsd):
            pass

        async def connect(self):
            connect_times["indigo"] = time.monotonic()

        async def send_button(self, _page, _code, state):
            pass

        async def close(self):
            pass

    monkeypatch.setattr(screen_stream, "UniversalHIDServiceService", FakeUHS)
    monkeypatch.setattr(screen_stream, "IndigoHIDService", FakeIndigo)

    try:
        assert await device_source._handle_touch(b'{"type":"contact","x":10,"y":20}') == (200, b"ok")
        assert set(connect_times) == {"uhs"}
        assert await device_source._handle_button(b'{"name":"home","state":"down"}') == (200, b"ok")
        assert set(connect_times) == {"uhs", "indigo"}
        assert connect_times["indigo"] - connect_times["uhs"] >= settle * 0.8
    finally:
        await device_source._stop_hid()


@pytest.mark.asyncio
async def test_keyboard_paces_after_uhs_and_before_indigo(device_source, monkeypatch):
    settle = 0.08
    monkeypatch.setattr(screen_stream, "_HID_CONNECT_SETTLE_SECONDS", settle)
    connect_times: dict[str, float] = {}

    class FakeUHS:
        def __init__(self, _rsd):
            pass

        async def connect(self):
            connect_times["uhs"] = time.monotonic()

        async def touchscreen_service_id(self, _display_id):
            return 257

        async def create_keyboard_service(self):
            connect_times["kb"] = time.monotonic()
            return 300

        async def send_keyboard(self, service_id, usages):
            assert service_id == 300

        async def close(self):
            pass

    class FakeIndigo:
        def __init__(self, _rsd):
            pass

        async def connect(self):
            connect_times["indigo"] = time.monotonic()

        async def send_button(self, _page, _code, state):
            pass

        async def close(self):
            pass

    monkeypatch.setattr(screen_stream, "UniversalHIDServiceService", FakeUHS)
    monkeypatch.setattr(screen_stream, "IndigoHIDService", FakeIndigo)

    try:
        assert await device_source._handle_key(b'{"usages":[4]}') == (200, b"ok")
        assert set(connect_times) == {"uhs", "kb"}
        assert connect_times["kb"] - connect_times["uhs"] >= settle * 0.8
        assert await device_source._handle_button(b'{"name":"home","state":"down"}') == (200, b"ok")
        assert set(connect_times) == {"uhs", "kb", "indigo"}
        assert connect_times["indigo"] - connect_times["kb"] >= settle * 0.8
    finally:
        await device_source._stop_hid()
