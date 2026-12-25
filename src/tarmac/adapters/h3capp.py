import asyncio
import logging
import re
import time
from pathlib import Path
from uuid import uuid4

import httpx

from tarmac.adapters._local import LocalAdapter, terminate
from tarmac.adapters.base import ProgressCallback
from tarmac.config import StorageConfig
from tarmac.core.scheduler import AdapterBusyError, AdapterOperationError
from tarmac.models import InvokeRequest, InvokeResult, Modality, ModelSpec

logger = logging.getLogger(__name__)
DEFAULT_TOKEN_FILE = Path("~/Library/Application Support/H3cApp/api-token").expanduser()
GENERATE_FIELDS = {
    "prompt", "seconds", "steps", "seed", "first_frame_path", "last_frame_path", "reference_paths",
    "forced_audio_path", "speed_mode", "reuse", "size_profile",
}


class H3cAppAdapter(LocalAdapter):
    name = "h3capp"
    supported_modalities = frozenset({Modality.VIDEO})
    base_url = "http://127.0.0.1:8420"
    poll_interval = 2

    def __init__(self, storage_cfg: StorageConfig, *, token_file: Path = DEFAULT_TOKEN_FILE):
        super().__init__(storage_cfg)
        self.token_file = token_file
        self._launched_by_tarmac = False
        self._launched_pid: int | None = None
        self._loaded: set[str] = set()
        self._inference = asyncio.Lock()
        self._active_model: str | None = None

    def _authentication(self) -> tuple[dict[str, str], str]:
        try:
            token = self.token_file.read_text(encoding="utf-8").strip()
        except (OSError, UnicodeError) as exc:
            raise AdapterOperationError(f"H3cApp: cannot read API token file {self.token_file}") from exc
        if not token or any(not 33 <= ord(char) <= 126 for char in token):
            raise AdapterOperationError(f"H3cApp: invalid API token file {self.token_file}")
        return {"Authorization": f"Bearer {token}"}, token

    def _check_response(self, response: httpx.Response, route: str, token: str) -> None:
        if response.is_success:
            return
        if response.status_code == 409:
            raise AdapterBusyError(f"H3cApp {route}: HTTP 409 (busy or unavailable)")
        detail = ""
        if response.is_stream_consumed and response.status_code not in {401, 403}:
            try:
                detail = str(response.json().get("error", "")).replace(token, "[redacted]")[:512]
            except (ValueError, AttributeError):
                detail = ""
        raise AdapterOperationError(f"H3cApp {route}: HTTP {response.status_code} {detail}".rstrip())

    async def _json(self, method: str, route: str, payload: dict | None = None):
        headers, token = self._authentication()
        try:
            async with httpx.AsyncClient(trust_env=False, timeout=10) as client:
                response = await client.request(method, self.base_url + route, json=payload, headers=headers)
            self._check_response(response, route, token)
            return response.json()
        except (httpx.RequestError, ValueError) as exc:
            # HTTP exceptions and response bodies can contain request details.
            raise AdapterOperationError(f"H3cApp {route} at {self.base_url}: {type(exc).__name__}") from None

    async def status(self) -> dict:
        return await self._json("GET", "/api/status")

    async def list_models(self) -> list[dict]:
        return await self._json("GET", "/api/models")

    @staticmethod
    def _busy(status: dict) -> bool:
        return any(status.get(key) for key in (
            "is_generating", "is_cancelling", "upscaling_video", "refmod_extracting",
        ))

    def active_http_port(self, model: ModelSpec) -> int | None:
        return 8420 if model.id in self._loaded else None

    async def _run_helper(self, args, *, capture=False):
        process = await self.spawn(args, stdout=asyncio.subprocess.PIPE if capture else asyncio.subprocess.DEVNULL,
                                   stderr=asyncio.subprocess.DEVNULL)
        try:
            output, _ = await process.communicate()
            return process.returncode, output
        finally:
            await terminate(process)

    async def _app_pids(self) -> set[int]:
        code, stdout = await self._run_helper(["/usr/bin/pgrep", "-x", "H3cApp"], capture=True)
        if code not in {0, 1}:
            raise AdapterOperationError("H3cApp: could not determine whether the app is running")
        return {int(pid) for pid in stdout.split()}

    async def _quit(self, *, explicitly_configured: bool = False) -> None:
        running = await self._app_pids()
        if running and (explicitly_configured or running == {self._launched_pid}):
            code, _ = await self._run_helper(["/usr/bin/osascript", "-e", 'tell application "H3cApp" to quit'])
            if code:
                raise AdapterOperationError("H3cApp: quit command failed")
        self._launched_by_tarmac = False
        self._launched_pid = None

    async def start(self, model: ModelSpec) -> None:
        self.environment()
        try:
            status = await self.status()
        except AdapterOperationError:
            status = None
        launched = False
        try:
            if status is None and not await self._app_pids():
                env = self.environment()
                args = ["/usr/bin/open", "-g", "-a", "/Applications/H3cApp.app"]
                for key in ("TMPDIR", "XDG_CACHE_HOME", "HF_HOME", "HF_HUB_CACHE", "HF_HUB_OFFLINE"):
                    args.extend(("--env", f"{key}={env[key]}"))
                code, _ = await self._run_helper(args)
                if code:
                    raise AdapterOperationError(f"{model.id}: could not launch H3cApp")
                self._launched_by_tarmac = launched = True
                pids = await self._app_pids()
                if len(pids) == 1:
                    self._launched_pid = next(iter(pids))
            async with asyncio.timeout(float(model.engine_config.get("startup_timeout", 90))):
                while status is None or status.get("engine_state") == "loading":
                    await asyncio.sleep(0.5)
                    try:
                        status = await self.status()
                    except AdapterOperationError as exc:
                        logger.debug("%s: waiting for H3cApp readiness: %s", model.id, exc)
            if str(status.get("engine_state")).startswith("failed"):
                raise AdapterOperationError(f"{model.id}: H3cApp engine initialization failed")
            if launched and self._launched_pid is None:
                pids = await self._app_pids()
                if len(pids) == 1:
                    self._launched_pid = next(iter(pids))
            self._loaded.add(model.id)
        except BaseException as exc:
            if launched:
                try:
                    await self._quit()
                except (OSError, AdapterOperationError) as cleanup:
                    logger.warning("%s: H3cApp launch cleanup failed: %s", model.id, cleanup)
            if isinstance(exc, TimeoutError):
                raise AdapterOperationError(f"{model.id}: H3cApp API readiness timed out at {self.base_url}") from exc
            raise

    async def health(self, model: ModelSpec) -> bool:
        if model.id not in self._loaded:
            return False
        try:
            status = await self.status()
        except AdapterOperationError:
            return False
        return status.get("engine_state") == "ready"

    async def _cancel_generation(self) -> None:
        try:
            status = await self.status()
        except AdapterOperationError:
            if await self._app_pids():
                raise
            self._active_model = None
            return
        if status.get("is_generating") and not status.get("is_cancelling"):
            await self._json("POST", "/api/cancel")
        async with asyncio.timeout(60):
            while status.get("is_generating") or status.get("is_cancelling"):
                await asyncio.sleep(self.poll_interval)
                status = await self.status()
        self._active_model = None

    async def stop(self, model: ModelSpec) -> None:
        if self._active_model == model.id:
            await self._cancel_generation()
        explicitly_configured = model.engine_config.get("quit_on_unload") is True
        if self._launched_by_tarmac or explicitly_configured:
            await self._quit(explicitly_configured=explicitly_configured)
        self._loaded.discard(model.id)

    async def _submit(self, model: ModelSpec, payload: dict) -> None:
        async def submit() -> None:
            accepted = await self._json("POST", "/api/generate", payload)
            if accepted.get("ok") is not True:
                raise AdapterOperationError(f"{model.id}: H3cApp did not acknowledge generation")
            self._active_model = model.id

        task = asyncio.create_task(submit())
        try:
            await asyncio.shield(task)
        except asyncio.CancelledError:
            # Resolve the acknowledgement before attempting to cancel an owned job.
            await asyncio.gather(task, return_exceptions=True)
            raise

    async def _download(self, destination: Path) -> None:
        route = "/api/result/video"
        headers, token = self._authentication()
        try:
            async with (
                httpx.AsyncClient(trust_env=False, timeout=60) as client,
                client.stream("GET", self.base_url + route, headers=headers) as response,
            ):
                self._check_response(response, route, token)
                with destination.open("xb") as output:
                    async for chunk in response.aiter_bytes(chunk_size=256 * 1024):
                        output.write(chunk)
            with destination.open("rb") as stream:
                header = stream.read(12)
            if len(header) < 12 or header[4:8] != b"ftyp":
                raise AdapterOperationError("H3cApp returned an invalid MP4 result")
        except (httpx.RequestError, OSError) as exc:
            raise AdapterOperationError(f"H3cApp {route}: {type(exc).__name__}") from None

    async def invoke(
        self, model: ModelSpec, request: InvokeRequest, *, progress: ProgressCallback | None = None,
    ) -> InvokeResult:
        if model.id not in self._loaded:
            raise AdapterOperationError(f"{model.id}: H3cApp model is not loaded")
        if self._inference.locked() or self._active_model is not None:
            raise AdapterBusyError(f"{model.id}: a Tarmac H3cApp generation is already active")
        async with self._inference:
            status = await self.status()
            if self._busy(status):
                raise AdapterBusyError(f"{model.id}: H3cApp is busy (HTTP 409)")
            if status.get("engine_state") != "ready":
                raise AdapterOperationError(f"{model.id}: H3cApp engine is not ready")
            payload = {"steps": 6, "seconds": 5, "speed_mode": "quality", "reuse": 1}
            payload.update({key: value for key, value in request.payload.items() if key in GENERATE_FIELDS})
            if size := request.payload.get("size"):
                payload["size_profile"] = f"custom-{size}" if re.fullmatch(r"\d+x\d+", size) else size
            if not isinstance(payload.get("prompt"), str) or not payload["prompt"].strip():
                raise AdapterOperationError(f"{model.id}: video prompt is required")
            destination = self.output_directory("videos") / f"{uuid4()}.mp4"
            started = time.monotonic()
            try:
                if progress:
                    await progress(0, "submitting video")
                async with asyncio.timeout(float(model.engine_config.get("generation_timeout", 1800))):
                    await self._submit(model, payload)
                    while True:
                        status = await self.status()
                        if not status.get("is_generating") and not status.get("is_cancelling"):
                            self._active_model = None
                            break
                        fraction = status.get("progress_fraction")
                        fraction = fraction if isinstance(fraction, (int, float)) and 0 <= fraction <= 1 else None
                        if progress:
                            await progress(fraction, status.get("phase") or status.get("stage_title"))
                        await asyncio.sleep(self.poll_interval)
                if status.get("error_message") or not status.get("result_available"):
                    raise AdapterOperationError(f"{model.id}: H3cApp generation ended without a video")
                if progress:
                    await progress(0.99, "downloading video")
                await self._download(destination)
            except BaseException as exc:
                destination.unlink(missing_ok=True)
                if self._active_model == model.id:
                    try:
                        await self._cancel_generation()
                    except (AdapterOperationError, TimeoutError) as cleanup:
                        logger.warning("%s: H3cApp cancellation could not be confirmed: %s", model.id, cleanup)
                if isinstance(exc, TimeoutError):
                    raise AdapterOperationError(f"{model.id}: H3cApp generation timed out") from exc
                raise
            return InvokeResult(data={
                "data": [{"path": str(destination)}], "path": str(destination),
                "elapsed_sec": time.monotonic() - started,
            })
