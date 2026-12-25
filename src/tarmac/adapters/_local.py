import asyncio
import fcntl
import os
import socket
from collections.abc import Awaitable, Callable, Iterator, Sequence
from contextlib import contextmanager
from pathlib import Path
from tempfile import TemporaryFile

from tarmac.adapters.base import EngineAdapter
from tarmac.config import StorageConfig
from tarmac.core import managed
from tarmac.core.scheduler import AdapterOperationError
from tarmac.core.volume import VolumeUnavailableError, build_subprocess_env
from tarmac.models import ModelSpec


@contextmanager
def reserve_managed_port() -> Iterator[int]:
    directory = managed.runtime_directory() / "ports"
    directory.mkdir(mode=0o700, exist_ok=True, parents=True)
    for port in range(19100, 19200):
        with (directory / str(port)).open("a") as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                with socket.socket() as listener:
                    listener.bind(("127.0.0.1", port))
            except OSError:
                continue
            yield port
            return
    raise AdapterOperationError("No available loopback port in 19100–19199")


async def terminate(process: asyncio.subprocess.Process) -> None:
    record = getattr(process, "_tarmac_record", None)
    # A child may exit while a grandchild still occupies its original group.
    # Once reaped, never signal a different leader that reused the PID.
    if process.returncode is None or (record and managed._identity(process.pid) is None):
        await managed.stop_group(process.pid)
    await process.wait()
    managed.forget(record)
    process._tarmac_record = None


class LocalAdapter(EngineAdapter):
    def __init__(self, storage_cfg: StorageConfig):
        self.storage_cfg = storage_cfg

    def environment(self) -> dict[str, str]:
        return build_subprocess_env(self.storage_cfg)

    def output_directory(self, category: str) -> Path:
        env = self.environment()
        path = (Path(env["TARMAC_OUTPUTS_ROOT"]) / category).resolve()
        if not path.is_relative_to(Path(env["TARMAC_OUTPUTS_ROOT"])):
            raise VolumeUnavailableError(f"Engine output directory escapes storage root: {path}")
        path.mkdir(parents=True, exist_ok=True)
        return path

    async def spawn(
        self, args: Sequence[str], *, model_id: str | None = None, extra_env: dict[str, str] | None = None, **kwargs,
    ) -> asyncio.subprocess.Process:
        env = self.environment()
        Path(env["TMPDIR"]).mkdir(parents=True, exist_ok=True)
        model_id = model_id or self.name
        env.update(extra_env or {})
        env.update(TARMAC_MANAGED_BY_PID=str(os.getpid()), TARMAC_SLOT_MODEL=model_id)

        async def launch():
            process = await asyncio.create_subprocess_exec(*args, env=env, start_new_session=True, **kwargs)
            try:
                process._tarmac_record = managed.register(process.pid, model_id)
            except BaseException:
                await terminate(process)
                raise
            return process

        task = asyncio.create_task(launch())
        try:
            return await asyncio.shield(task)
        except asyncio.CancelledError:
            process = (await asyncio.gather(task, return_exceptions=True))[0]
            if isinstance(process, asyncio.subprocess.Process):
                await terminate(process)
            raise


class CommandAdapter(LocalAdapter):
    """A logical residency slot with inference in a short-lived subprocess."""

    def __init__(self, storage_cfg: StorageConfig):
        super().__init__(storage_cfg)
        self._loaded: set[str] = set()
        self._active: dict[str, asyncio.subprocess.Process] = {}
        self._inference = asyncio.Lock()

    async def start(self, model: ModelSpec) -> None:
        self.environment()
        if not model.path.exists():
            raise AdapterOperationError(f"{model.id}: model path missing: {model.path}")
        self._loaded.add(model.id)

    async def health(self, model: ModelSpec) -> bool:
        return model.id in self._loaded

    async def stop(self, model: ModelSpec) -> None:
        self._loaded.discard(model.id)
        if process := self._active.get(model.id):
            await terminate(process)

    async def run_command(
        self, model: ModelSpec, args: list[str], stdin: bytes | None = None, *,
        on_output: Callable[[bytes], Awaitable[None]] | None = None,
    ) -> None:
        async with self._inference:
            if not await self.health(model):
                raise AdapterOperationError(f"{model.id}: {self.name} model is not loaded")
            with TemporaryFile(dir=self.output_directory("tmp")) as log:
                try:
                    process = await self.spawn(
                        args, model_id=model.id, stdin=asyncio.subprocess.PIPE if stdin is not None else asyncio.subprocess.DEVNULL,
                        stdout=log, stderr=log,
                    )
                except OSError as exc:
                    raise AdapterOperationError(f"{model.id}: cannot start {args[0]}: {exc}") from exc
                self._active[model.id] = process
                try:
                    communication = asyncio.create_task(process.communicate(stdin))
                    try:
                        offset, remainder = 0, b""
                        while on_output is not None:
                            await asyncio.wait({communication}, timeout=0.4)
                            chunk = os.pread(log.fileno(), 16384, offset)
                            offset += len(chunk)
                            records = (remainder + chunk).replace(b"\r", b"\n").split(b"\n")
                            remainder = records.pop()[-2048:]
                            if records:
                                await on_output(b"\n".join(records))
                            if communication.done() and len(chunk) < 16384:
                                await on_output(remainder)
                                break
                        await communication
                    finally:
                        if not communication.done():
                            communication.cancel()
                            await asyncio.gather(communication, return_exceptions=True)
                    if process.returncode:
                        log.seek(max(0, log.seek(0, 2) - 2048))
                        message = log.read().decode(errors="replace").strip()
                        raise AdapterOperationError(
                            f"{model.id}: {self.name} exited {process.returncode}: {message}"
                        )
                finally:
                    await terminate(process)
                    self._active.pop(model.id, None)
