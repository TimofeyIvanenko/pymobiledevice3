import asyncio
import contextlib
import logging
import os
import shutil
import signal
import tempfile
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Optional

from pymobiledevice3.remote.core_device.screen_stream import ScreenStreamServer
from pymobiledevice3.remote.remote_service_discovery import RemoteServiceDiscoveryService

logger = logging.getLogger(__name__)
RESTART_DELAY = 3.0
PROCESS_STOP_TIMEOUT = 3.0


@dataclass(frozen=True)
class ScreenLiveKitOptions:
    livekit_url: str
    token_file: Path
    publisher: Path
    bind: str = "127.0.0.1"
    http_port: int = 8080
    display_id: Optional[int] = None
    password: Optional[str] = None
    https: bool = False
    video_bitrate_cap: int = 1_000_000
    control_socket_dir: Optional[Path] = None


async def stop_publisher(process: asyncio.subprocess.Process) -> None:
    if process.returncode is not None:
        return
    with contextlib.suppress(ProcessLookupError):
        process.terminate()
    try:
        await asyncio.wait_for(process.wait(), timeout=PROCESS_STOP_TIMEOUT)
    except asyncio.TimeoutError:
        with contextlib.suppress(ProcessLookupError):
            process.kill()
        await process.wait()


async def start_publisher(arguments: list[str], environment: dict[str, str]) -> asyncio.subprocess.Process:
    spawning = asyncio.create_task(asyncio.create_subprocess_exec(*arguments, env=environment))
    try:
        return await asyncio.shield(spawning)
    except asyncio.CancelledError:
        process = await spawning
        await stop_publisher(process)
        raise


async def supervise_publisher(arguments: list[str], environment: dict[str, str]) -> None:
    while True:
        try:
            process = await start_publisher(arguments, environment)
        except OSError:
            logger.exception("could not start the LiveKit publisher; retrying in %.0fs", RESTART_DELAY)
            await asyncio.sleep(RESTART_DELAY)
            continue
        try:
            status = await process.wait()
        finally:
            await stop_publisher(process)
        logger.warning("LiveKit publisher exited with status %d; restarting in %.0fs", status, RESTART_DELAY)
        await asyncio.sleep(RESTART_DELAY)


def source_url(server: ScreenStreamServer, https: bool) -> str:
    address = server.http_address
    if address is None:
        raise RuntimeError("screen HTTP server is not ready")
    host, port = address
    if host == "0.0.0.0":
        host = "127.0.0.1"
    elif host == "::":
        host = "::1"
    if ":" in host:
        host = f"[{host}]"
    return f"{'https' if https else 'http'}://{host}:{port}"


async def run_source_session(
    server: ScreenStreamServer, options: ScreenLiveKitOptions, stop_event: asyncio.Event
) -> None:
    serving = asyncio.create_task(server.serve(stop_event=stop_event))
    ready = asyncio.create_task(server.http_ready.wait())
    stopping = asyncio.create_task(stop_event.wait())
    publisher: Optional[asyncio.Task[None]] = None
    certificate_directory: Optional[str] = None
    try:
        done, _ = await asyncio.wait({serving, ready, stopping}, return_when=asyncio.FIRST_COMPLETED)
        if serving in done:
            await serving
            return
        if stopping in done:
            await serving
            return
        arguments = [
            str(options.publisher),
            "-livekit-url",
            options.livekit_url,
            "-token-file",
            str(options.token_file),
            "-source",
            source_url(server, options.https),
        ]
        environment = os.environ.copy()
        environment.pop("PYMOBILEDEVICE3_LIVEKIT_SOURCE_PASSWORD", None)
        environment.pop("PYMOBILEDEVICE3_LIVEKIT_SOURCE_CA", None)
        if options.password is not None:
            environment["PYMOBILEDEVICE3_LIVEKIT_SOURCE_PASSWORD"] = options.password
        if options.https:
            if server.https_certificate is None:
                raise RuntimeError("HTTPS source did not provide its public certificate")
            certificate_directory = await asyncio.to_thread(tempfile.mkdtemp, prefix="pmd3-livekit-")
            certificate = Path(certificate_directory) / "source.pem"
            await asyncio.to_thread(certificate.write_bytes, server.https_certificate)
            environment["PYMOBILEDEVICE3_LIVEKIT_SOURCE_CA"] = str(certificate)
        publisher = asyncio.create_task(supervise_publisher(arguments, environment))
        done, _ = await asyncio.wait({serving, publisher, stopping}, return_when=asyncio.FIRST_COMPLETED)
        if publisher in done:
            await publisher
        if serving in done or stopping in done:
            await serving
    finally:
        tasks: list[asyncio.Task[Any]] = [serving, ready, stopping]
        if publisher is not None:
            tasks.append(publisher)
        for task in tasks:
            if not task.done():
                task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)
        if certificate_directory is not None:
            await asyncio.to_thread(shutil.rmtree, certificate_directory)


async def serve_livekit(rsd: RemoteServiceDiscoveryService, options: ScreenLiveKitOptions) -> None:
    if not options.livekit_url.strip():
        raise ValueError("LiveKit server URL is required")
    if options.video_bitrate_cap < 0:
        raise ValueError("video bitrate cap cannot be negative")
    executable = await asyncio.to_thread(shutil.which, str(options.publisher))
    if executable is None:
        raise ValueError("LiveKit publisher is not executable; build misc/webrtc-publisher first")
    stop_event = asyncio.Event()
    loop = asyncio.get_running_loop()
    handlers: dict[signal.Signals, Any] = {}
    try:
        for signum in (signal.SIGINT, signal.SIGTERM):
            previous = signal.getsignal(signum)
            try:
                loop.add_signal_handler(signum, stop_event.set)
            except (NotImplementedError, RuntimeError):
                continue
            handlers[signum] = previous
        while not stop_event.is_set():
            server = ScreenStreamServer(
                rsd,
                bind=options.bind,
                http_port=options.http_port,
                display_id=options.display_id,
                password=options.password,
                https=options.https,
                video_bitrate_cap=options.video_bitrate_cap,
                control_socket_dir=options.control_socket_dir,
            )
            try:
                await run_source_session(server, options, stop_event)
            except OSError:
                logger.exception("screen source failed; restarting in %.0fs", RESTART_DELAY)
                with contextlib.suppress(asyncio.TimeoutError):
                    await asyncio.wait_for(stop_event.wait(), timeout=RESTART_DELAY)
            else:
                return
    finally:
        for signum, previous in handlers.items():
            loop.remove_signal_handler(signum)
            signal.signal(signum, previous)
