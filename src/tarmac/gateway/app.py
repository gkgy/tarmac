import asyncio
import base64
import binascii
import logging
import math
import os
import subprocess
import time
from collections.abc import AsyncIterator
from contextlib import AbstractAsyncContextManager, asynccontextmanager
from ipaddress import ip_address
from pathlib import Path
from typing import Annotated, Any, Literal
from urllib.parse import quote, urlsplit
from uuid import uuid4

import httpx
import uvicorn
from anyio import create_task_group
from fastapi import Depends, FastAPI, HTTPException, Query, Request, Response
from fastapi.responses import JSONResponse, StreamingResponse
from pydantic import BaseModel, ConfigDict, Field, StrictBool
from starlette.datastructures import UploadFile
from starlette.formparsers import MultiPartException, MultiPartParser
from starlette.requests import ClientDisconnect
from starlette.types import Receive, Scope, Send

from tarmac.adapters.registry import (
    AdapterRegistry,
    AdapterUnavailableError,
    build_default_adapters,
)
from tarmac.config import TarmacConfig, load_model_catalog, load_tarmac_config
from tarmac.core import splash_control
from tarmac.core.activity import identify_activity, label, metadata
from tarmac.core.auto_router import resolve_auto_route, validate_auto_route_config
from tarmac.core.external import attachment
from tarmac.core.gpu_activity import gpu_busy
from tarmac.core.incidents import IncidentJournal
from tarmac.core.jobs import JobQueue
from tarmac.core.managed import sweep_orphans
from tarmac.core.memory import probe_memory
from tarmac.core.parameters import recommendation
from tarmac.core.scheduler import (
    DEFAULT_BUSY_RETRY_AFTER_SEC,
    MAX_RETRY_AFTER_SEC,
    AdapterBusyError,
    AdapterOperationError,
    ContextLengthExceeded,
    DrainTimeoutError,
    MemoryBudgetError,
    MemoryLeaseScheduler,
    ModelBusyError,
    ModelNotFoundError,
    request_source,
)
from tarmac.core.tool_guard import apply_tool_loop_guard
from tarmac.core.upgrades import (
    ENGINES,
    UpgradeError,
    apply_upgrade,
    plan_upgrades,
    recent_upgrade_history,
    run_doctor,
)
from tarmac.core.volume import VolumeGuard, VolumeUnavailableError
from tarmac.core.worker import JobWorker
from tarmac.gateway.dashboard import install_dashboard, memory_breakdown
from tarmac.models import (
    InvokeRequest,
    JobRecord,
    JobStatus,
    Modality,
    ModelCatalog,
    ModelSpec,
)
from tarmac.registry.connect import ConnectError, apply_pi_connection, inspect_pi

MAX_AUDIO_BYTES = 25 * 1024**2
MAX_IMAGE_BYTES = 25 * 1024**2
MAX_MULTIPART_BYTES = max(MAX_AUDIO_BYTES, MAX_IMAGE_BYTES) + 64 * 1024


class SplashIdleRequest(BaseModel):
    minutes: int | None = Field(default=None, strict=True, ge=1, le=1440)
    model_id: str | None = None


class MediaMultipartParser(MultiPartParser):
    # The request bound also keeps accepted upload data in memory.
    spool_max_size = MAX_MULTIPART_BYTES


class UploadLimitExceeded(MultiPartException):
    pass


async def _bounded_body(request: Request, limit: int):
    size = 0
    async for chunk in request.stream():
        size += len(chunk)
        if size > limit:
            raise UploadLimitExceeded("Media request exceeds the size limit")
        yield chunk


class ModelRequest(BaseModel):
    model_config = ConfigDict(extra="allow")

    model: str = Field(min_length=1)


async def _media_parameters(request: Request, media: str, limit: int) -> dict:
    content_type = request.headers.get("content-type", "").split(";", 1)[0].strip().lower()
    encoded_key = f"{media}_base64"
    try:
        if content_type == "multipart/form-data":
            parser = MediaMultipartParser(
                request.headers, _bounded_body(request, MAX_MULTIPART_BYTES), max_files=1, max_fields=20,
            )
            form = await parser.parse()
            try:
                values = dict(form)
                upload = values.pop("file", None)
                if media in values or encoded_key in values or any(isinstance(v, UploadFile) for v in values.values()):
                    raise HTTPException(422, "Use file or path for multipart media")
                if upload is not None:
                    if not isinstance(upload, UploadFile):
                        raise HTTPException(422, "file must be a multipart upload")
                    if upload.size is not None and upload.size > limit:
                        raise UploadLimitExceeded(f"{media.capitalize()} exceeds the size limit")
                    values[media] = await upload.read(limit + 1)
                    if media == "image" and upload.filename:
                        metadata.set({**(metadata.get() or {}), "title": label(Path(upload.filename).name)})
                    if media == "audio":
                        values["filename"] = upload.filename
            finally:
                await form.close()
        elif content_type == "application/json":
            raw = bytearray()
            async for chunk in _bounded_body(request, (limit * 4 // 3) + 8192):
                raw.extend(chunk)
            try:
                values = ModelRequest.model_validate_json(raw).model_dump()
            except ValueError as exc:
                raise HTTPException(422, "Expected a JSON object with a model ID") from exc
            if media in values:
                raise HTTPException(422, f"Use {encoded_key} for JSON media")
        else:
            raise HTTPException(415, "Use multipart/form-data or application/json")
        model_id = values.get("model")
        if not isinstance(model_id, str) or not model_id.strip():
            raise HTTPException(422, "A model ID is required")
        if sum(key in values for key in (media, "path", encoded_key)) != 1:
            raise HTTPException(422, f"Provide exactly one of file, path, or {encoded_key}")
        if "path" in values and (not isinstance(values["path"], str) or not values["path"].strip()):
            raise HTTPException(422, "path must be a nonempty string")
        if encoded_key in values:
            try:
                values[media] = base64.b64decode(values.pop(encoded_key), validate=True)
            except (ValueError, TypeError, binascii.Error) as exc:
                raise HTTPException(422, f"Invalid {encoded_key}") from exc
        if media in values and len(values[media]) > limit:
            raise UploadLimitExceeded(f"{media.capitalize()} exceeds the size limit")
        return values
    except UploadLimitExceeded as exc:
        raise HTTPException(413, str(exc)) from exc
    except MultiPartException as exc:
        raise HTTPException(400, str(exc)) from exc


class ChatRequest(ModelRequest):
    messages: list[dict[str, Any]] = Field(min_length=1)
    temperature: float | None = Field(default=None, ge=0, le=2)
    max_tokens: int | None = Field(default=None, gt=0)
    stream: bool = False


class ChatStreamingResponse(StreamingResponse):
    def __init__(
        self,
        stream: AbstractAsyncContextManager[AsyncIterator[bytes]],
        extra_headers: dict[str, str] | None = None,
    ):
        headers = {
            "Cache-Control": "no-store",
            "X-Accel-Buffering": "no",
            **(extra_headers or {}),
        }
        super().__init__(iter(()), media_type="text/event-stream", headers=headers)
        self._stream = stream

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        failure = None
        async with create_task_group() as group:
            async def watch_disconnect():
                await self.listen_for_disconnect(receive)
                group.cancel_scope.cancel()

            group.start_soon(watch_disconnect)
            try:
                # Start watching before the handshake. Headers are sent only if it succeeds.
                async with self._stream as body:
                    self.body_iterator = body
                    await self.stream_response(send)
            except OSError:
                failure = ClientDisconnect()
            except Exception as exc:  # noqa: BLE001 - re-raise outside the task group for FastAPI's handlers.
                failure = exc
            finally:
                group.cancel_scope.cancel()
        if failure is not None:
            raise failure


class ImageRequest(ModelRequest):
    prompt: str = Field(min_length=1)
    n: int = Field(default=1, ge=1)


class VideoRequest(ModelRequest):
    model_config = ConfigDict(extra="forbid")

    prompt: str = Field(min_length=1)
    seconds: int | None = Field(default=None, ge=1, le=15)
    size: str | None = None
    steps: int | None = Field(default=None, gt=0)
    seed: int | None = Field(default=None, ge=0, le=2**64 - 1)
    first_frame_path: str | None = None
    last_frame_path: str | None = None
    reference_paths: list[str] | None = None
    forced_audio_path: str | None = None
    async_mode: bool = True


class SpeechRequest(ModelRequest):
    input: str = Field(min_length=1)
    voice: str = "alloy"


class JobSubmission(BaseModel):
    model_id: str
    modality: Modality | None = None
    payload: dict[str, Any] = Field(default_factory=dict)
    priority: int = Field(default=0, ge=-(2**63), le=2**63 - 1)


class ReclaimRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")
    confirm: StrictBool = False
    allow_stop: StrictBool = False


class UpgradeRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")

    engine: str
    dry_run: StrictBool = True


def _retry_after_header(exc: Exception) -> str | None:
    if not isinstance(exc, (DrainTimeoutError, ModelBusyError)):
        return None
    default = getattr(exc, "default_retry_after", DEFAULT_BUSY_RETRY_AFTER_SEC)
    raw = getattr(exc, "retry_after", None)
    if (
        raw is None
        or isinstance(raw, bool)
        or not isinstance(raw, (int, float))
        or not math.isfinite(raw)
        or raw < 0
    ):
        seconds = default
    else:
        seconds = math.ceil(raw)
    return str(min(seconds, MAX_RETRY_AFTER_SEC))


def _loopback(host: str | None) -> bool:
    if host == "localhost":
        return True
    try:
        return ip_address(host or "").is_loopback
    except ValueError:
        return False


def _require_local_action(request: Request) -> None:
    origin = request.headers.get("origin")
    if (
        request.client is None or not _loopback(request.client.host) or not _loopback(request.url.hostname)
        or request.headers.get("sec-fetch-site") not in {None, "same-origin"}
        or (origin is not None and origin != str(request.base_url).rstrip("/"))
        or urlsplit(str(request.base_url)).username is not None
    ):
        raise HTTPException(403, "This operation requires a same-origin loopback client")


def create_app(
    config: TarmacConfig, catalog: ModelCatalog, adapters: AdapterRegistry | None = None,
    memory_probe=None, volume_guard=None, *, start_worker: bool = True, events_interval: float = 2.0,
) -> FastAPI:
    adapters = adapters if adapters is not None else build_default_adapters(config.storage)
    memory_probe = memory_probe if memory_probe is not None else probe_memory
    volume_guard = volume_guard if volume_guard is not None else VolumeGuard(config.storage)
    scheduler = MemoryLeaseScheduler(config.memory, catalog, adapters, volume_guard, memory_probe)
    jobs = JobQueue(config.database.path)
    scheduler.incidents = IncidentJournal(jobs.path, memory_probe)
    worker = JobWorker(jobs, scheduler)

    @asynccontextmanager
    async def lifespan(app: FastAPI):
        await sweep_orphans()
        await jobs.init()
        if config.sync_orca_models:
            try:
                await asyncio.to_thread(apply_pi_connection, Path.home(), catalog, sync_models=True)
            except ConnectError as exc:
                logging.getLogger(__name__).warning("Could not sync Orca/Pi model catalog: %s", exc)
        for model in catalog.models:
            if model.engine == "auto_route":
                route_issues = validate_auto_route_config(model, scheduler.models)
                if route_issues:
                    logging.getLogger(__name__).warning(
                        "Invalid auto_route configuration for %s: %s", model.id, "; ".join(route_issues),
                    )
        scheduler.start_reaper()
        if start_worker:
            worker.start()
        try:
            yield
        finally:
            try:
                await worker.stop()
            finally:
                await scheduler.stop_reaper()
                await scheduler.evict_all(include_micro=True)

    async def identify_source(http: Request):
        await identify_activity(http)
        request_source.set(metadata.get()["source"])

    app = FastAPI(title="Tarmac", version="0.7.7", lifespan=lifespan, dependencies=[Depends(identify_source)])
    app.state.scheduler = scheduler
    app.state.jobs = jobs
    app.state.worker = worker

    for error_type, status_code in (
        (ModelNotFoundError, 404), (AdapterUnavailableError, 503), (MemoryBudgetError, 503),
        (VolumeUnavailableError, 503), (DrainTimeoutError, 409), (ModelBusyError, 409),
        (AdapterBusyError, 409), (AdapterOperationError, 502),
    ):
        async def handler(request: Request, exc: Exception, code: int = status_code):
            error = {"message": str(exc), "type": type(exc).__name__}
            if isinstance(exc, ContextLengthExceeded):
                code = 400
                error.update(type="invalid_request_error", code="context_length_exceeded")
            if isinstance(exc, AdapterOperationError) and exc.upstream_status == 507:
                code = 507
                error["upstream_status"] = 507
            if isinstance(exc, MemoryBudgetError):
                error.update(blockers=exc.blockers, guidance=exc.guidance)
            headers: dict[str, str] | None = None
            if code == 409:
                retry_after = _retry_after_header(exc)
                if retry_after is not None:
                    headers = {"Retry-After": retry_after}
            return JSONResponse({"error": error}, status_code=code, headers=headers)

        app.add_exception_handler(error_type, handler)

    from tarmac.registry.branding import aliases, published
    chat_aliases = aliases(catalog, config)

    from tarmac.gateway.onboard import install
    install(app, config, catalog, scheduler, chat_aliases, _require_local_action)

    from tarmac.gateway.systemone import install_systemone
    install_systemone(app, catalog, scheduler)

    from tarmac.gateway.prefill import install_prefill
    install_prefill(app, scheduler, jobs, chat_aliases)

    def invocation(request: ModelRequest, modalities: set[Modality]) -> InvokeRequest:
        alias_model = chat_aliases.get(request.model)
        model = alias_model or scheduler.get_model(request.model)
        if model.modality not in modalities:
            raise HTTPException(400, f"Model {model.id} does not support this endpoint")
        payload = request.model_dump(exclude={"model"}, exclude_none=True)
        return InvokeRequest(model_id=model.id, payload=payload, chat_alias=request.model if alias_model and request.model != model.id else None)

    async def invoke(request: ModelRequest, modalities: set[Modality]) -> dict:
        result = await scheduler.invoke(invocation(request, modalities))
        return result.data

    async def enqueue(model: ModelSpec, payload: dict, priority: int = 0) -> JobRecord:
        async with scheduler.foreground(model.id, "enqueue"):
            job = await jobs.submit(model.id, model.modality, payload, priority)
            worker.wake()
        return job

    def audio_response(data: dict) -> Response:
        output_path = quote(data.get("path", ""), safe="/")
        return Response(data["audio"], media_type=data["media_type"], headers={
            "X-Tarmac-Output-Path": output_path,
            "X-Legion-Output-Path": output_path,
        })

    @app.get("/health")
    async def health(response: Response):
        response.headers["X-Tarmac-Pid"] = str(os.getpid())
        return {"status": "ok"}

    @app.get("/v1/models")
    async def list_models():
        display = published(catalog, config)
        return {"object": "list", "data": [
            {"id": model.id, "object": "model", "created": 0, "owned_by": "Tarmac", "provider": "Tarmac",
             "name": display[model.id], "display_name": display[model.id],
             **({"context_length": model.engine_config["context_size"]} if "context_size" in model.engine_config else {})}
            for model in catalog.models if model.modality != Modality.DECISION
        ]}

    @app.get("/api/model-recommendations")
    async def model_recommendations():
        memory = await asyncio.to_thread(memory_probe)
        return {
            "total_gb": memory.total_gb, "pressure": memory.pressure_level,
            "data": [recommendation(model, memory.pressure_level) for model in catalog.models],
        }

    @app.get("/api/incidents")
    async def incidents(limit: int = Query(default=50, ge=1, le=500)):
        return await scheduler.incidents.history(limit)

    @app.get("/api/activity")
    async def current_activity():
        queued = await jobs.waiting_activity()
        snapshot = scheduler.activity.snapshot(queued)
        snapshot["idle"] = scheduler.idle_model_ids()
        return snapshot

    @app.get("/api/models")
    async def catalog_models(modality: Modality | None = None):
        return {"data": [
            model.model_dump(mode="json", exclude={"engine_config"}) | {"loaded": model.id in scheduler._slots,
                "over_budget": model.est_ram_gb > config.memory.hard_budget_gb}
            for model in catalog.models if modality is None or model.modality == modality
        ]}

    def _reject_virtual_auto_route(model: ModelSpec) -> None:
        if model.engine == "auto_route":
            raise HTTPException(
                400, f"Virtual auto_route model {model.id} is only supported by /v1/chat/completions",
            )

    @app.post("/api/background-{kind}")
    async def background_inference(kind: Literal["ocr", "text"], request: ChatRequest):
        call = invocation(request, {Modality.VLM} if kind == "ocr" else {Modality.LLM, Modality.VLM})
        _reject_virtual_auto_route(scheduler.get_model(call.model_id))
        if request.stream:
            raise HTTPException(400, "Background inference returns one complete result")
        epoch = scheduler.foreground_epoch
        memory, queued, gpu = await asyncio.gather(
            asyncio.to_thread(memory_probe), jobs.has_outstanding(), asyncio.to_thread(gpu_busy),
        )
        result = await scheduler.run_background(kind, call, memory, queued, gpu, epoch=epoch)
        return result.data

    @app.post("/v1/chat/completions")
    async def chat(request: ChatRequest, http: Request, http_response: Response):
        call = invocation(request, {Modality.LLM, Modality.VLM})
        model = scheduler.get_model(call.model_id)
        extra_headers: dict[str, str] = {}
        if model.engine == "auto_route":
            decision = await resolve_auto_route(
                model,
                request.messages,
                scheduler,
                tools=call.payload.get("tools"),
                tool_choice=call.payload.get("tool_choice"),
            )
            target_model = scheduler.get_model(decision.target_model_id)
            if target_model.engine == "auto_route":
                raise AdapterOperationError(
                    f"{model.id}: auto_route target {target_model.id} cannot be another auto_route model"
                )
            if target_model.modality not in {Modality.LLM, Modality.VLM}:
                raise HTTPException(400, f"Model {target_model.id} does not support this endpoint")
            call = call.model_copy(update={"model_id": target_model.id, "chat_alias": None})
            model = target_model
            extra_headers.update({
                "X-Tarmac-Routed-Model": decision.target_model_id,
                "X-Tarmac-Route-Reason": decision.reason,
            })
            for header_name, header_value in extra_headers.items():
                http_response.headers[header_name] = header_value
        legacy = model.engine_config.get("legacy_pi_context")
        # Pi can also clamp a current Orca tool session before the advertised window is full.
        clamp_floor = model.engine_config.get("orca_pi_clamp_min_input")
        legacy_client = legacy and "x-tarmac-catalog" not in http.headers
        budget_keys = [key for key in ("max_tokens", "max_completion_tokens") if key in call.payload]
        if ((legacy_client or clamp_floor) and budget_keys and all(call.payload[key] == 1 for key in budget_keys)
                and http.headers.get("user-agent", "").startswith("pi/")
                and call.payload.get("tools") and any(
                    m.get("role") == "system" and isinstance(m.get("content"), str)
                    and "a bot that runs in Orca" in m["content"] for m in request.messages)):
            # The estimator may exhaust the output budget with room left on the engine.
            # Confirm the real prompt size before repairing the budget; never forward probe output.
            probe = call.payload | {"stream": False}
            probe.pop("stream_options", None)
            sample = (await scheduler.invoke(call.model_copy(update={"payload": probe}))).data
            used = (sample.get("usage") or {}).get("prompt_tokens", 0)
            choice = next(iter(sample.get("choices") or []), {})
            truncated = choice.get("finish_reason") == "length"
            if (legacy_client and used >= legacy) or (clamp_floor and used >= clamp_floor and truncated):
                memory = await asyncio.to_thread(memory_probe)
                default = recommendation(model, memory.pressure_level)["defaults"]["max_tokens"]
                window = model.engine_config["context_size"]
                if clamp_floor:
                    window = min(window, model.engine_config["working_context"])
                room = window - used
                if room < 2:
                    raise ContextLengthExceeded(
                        f"{model.id}: input exceeds the context window for a reply ({used} input tokens).",
                        upstream_status=400,
                    )
                cap = min(default, room)
                for key in budget_keys:
                    call.payload[key] = cap
                await scheduler.incidents.action(model, model, "recover_stale_orca_context_budget")
            elif not request.stream:
                return sample
        guarded_payload, guard_headers = apply_tool_loop_guard(
            call.payload, enabled=config.tool_loop_guard,
        )
        if guard_headers:
            call = call.model_copy(update={"payload": guarded_payload})
            extra_headers.update(guard_headers)
            for header_name, header_value in guard_headers.items():
                http_response.headers[header_name] = header_value
        if request.stream:
            return ChatStreamingResponse(scheduler.stream_invoke(call), extra_headers=extra_headers)
        result = (await scheduler.invoke(call)).data
        if "choices" in result:
            return result
        response = {
            "id": f"chatcmpl-{uuid4().hex}", "object": "chat.completion",
            "created": int(time.time()), "model": request.model,
            "choices": [{"index": 0, "message": {"role": "assistant", "content": result["text"]},
                         "finish_reason": "stop"}],
        }
        if "usage" in result:
            response["usage"] = result["usage"]
        return response

    @app.post("/v1/images/generations")
    async def images(request: ImageRequest):
        return {"created": int(time.time()), **await invoke(request, {Modality.IMAGE})}

    @app.post("/v1/videos/generations", responses={202: {"model": JobRecord}})
    async def videos(request: VideoRequest, response: Response):
        model = chat_aliases.get(request.model) or scheduler.get_model(request.model)
        if model.modality != Modality.VIDEO:
            raise HTTPException(400, f"Model {model.id} does not support this endpoint")
        payload = request.model_dump(exclude={"model", "async_mode"}, exclude_none=True)
        if request.async_mode:
            response.status_code = 202
            return await enqueue(model, payload)
        result = await scheduler.invoke(InvokeRequest(model_id=model.id, payload=payload))
        return result.data

    @app.post("/api/invoke")
    async def invoke_model(request: InvokeRequest):
        _reject_virtual_auto_route(scheduler.get_model(request.model_id))
        result = await scheduler.invoke(request)
        if isinstance(result.data.get("audio"), bytes):
            return audio_response(result.data)
        return result.data

    @app.post("/v1/audio/transcriptions")
    async def transcriptions(request: Request):
        values = await _media_parameters(request, "audio", MAX_AUDIO_BYTES)
        return await invoke(ModelRequest.model_validate(values), {Modality.ASR})

    @app.post("/v1/ocr")
    async def ocr(request: Request):
        values = await _media_parameters(request, "image", MAX_IMAGE_BYTES)
        prompt = values.get("prompt")
        if prompt is not None and (not isinstance(prompt, str) or not prompt.strip()):
            raise HTTPException(422, "prompt must be a nonempty string")
        return await invoke(ModelRequest.model_validate(values), {Modality.OCR})

    @app.post("/v1/audio/speech")
    async def speech(request: SpeechRequest):
        result = await invoke(request, {Modality.TTS})
        return audio_response(result)

    def splash_key_file():
        for model in catalog.models:
            target = attachment(model)
            if target and target[:2] == ("Splash", 8000):
                return Path(model.engine_config.get("api_key_file", "~/.omlx/settings.json")).expanduser()
        raise HTTPException(404, "No attached Splash Local service")

    @app.get("/api/splash/idle")
    def splash_idle():
        return splash_control.describe(splash_key_file())

    @app.post("/api/splash/idle")
    async def set_splash_idle(body: SplashIdleRequest, request: Request):
        _require_local_action(request)
        if body.model_id is not None:
            model = scheduler.get_model(body.model_id)
            if model.engine != "splash" or not model.engine_config.get("managed") or body.minutes is not None:
                raise HTTPException(422, "Specify a managed Splash model ID for idle release")
            return {"model_id": model.id, "unloaded": await scheduler.evict_model(model.id)}
        if body.minutes is None:
            raise HTTPException(422, "Specify idle minutes or a managed model ID")
        key_file = splash_key_file()
        try:
            await asyncio.to_thread(splash_control.apply, key_file, body.minutes)
        except splash_control.PolicyError as error:
            if str(error) == "busy":
                raise HTTPException(
                    409, str(error), headers={"Retry-After": str(DEFAULT_BUSY_RETRY_AFTER_SEC)},
                ) from error
            raise HTTPException(503, str(error)) from error
        except (httpx.HTTPError, OSError, ValueError, subprocess.SubprocessError) as error:
            raise HTTPException(503, "unavailable") from error
        return splash_control.describe(key_file)

    @app.post("/api/memory/reclaim-external")
    async def reclaim_external(body: ReclaimRequest, request: Request):
        _require_local_action(request)
        if not config.external_coordination or (body.allow_stop and not config.external_launchctl_stop):
            raise HTTPException(403, "Requested external coordination is disabled")
        if not body.confirm:
            raise HTTPException(400, "Explicit confirmation required")
        return await scheduler.reclaim_external(body.allow_stop)

    @app.get("/api/status")
    async def status(ocr_model: str | None = None, background_model: str | None = None):
        memory, volume, count, external = await asyncio.gather(
            asyncio.to_thread(memory_probe), asyncio.to_thread(volume_guard.status), jobs.queued_count(),
            scheduler.external_services(),
        )
        gpu = await asyncio.to_thread(gpu_busy) if ocr_model else False
        background_state = scheduler.background_reason(memory, count, gpu, background_model)
        scheduler_state = scheduler.status()
        for slot in scheduler_state["loaded_slots"]:
            slot["model"].pop("engine_config", None)
        return {
            "version": app.version, "current_tasks": scheduler.activity.snapshot([])["active"], "memory": memory, "volume": volume,
            "memory_breakdown": memory_breakdown(memory, scheduler_state, external, scheduler.unmanaged_processes),
            "scheduler": scheduler_state, "queued_jobs_count": count,
            "background_ocr": {"state": background_state},
            "background": {"state": background_state, "grace_sec": config.memory.foreground_grace_sec},
            "external_services": external, "unmanaged_processes": scheduler.unmanaged_processes,
            "external_coordination": config.external_coordination,
            "external_launchctl_stop": config.external_launchctl_stop,
        }

    install_dashboard(app, status, jobs, config.storage, volume_guard, events_interval)

    @app.get("/api/connect")
    async def connection_status(response: Response):
        response.headers["Cache-Control"] = "no-store"
        return await asyncio.to_thread(inspect_pi, Path.home())

    @app.get("/api/engines/doctor")
    async def engine_doctor(check_remote: bool = False):
        return await run_doctor(config, catalog, check_remote=check_remote)

    @app.get("/api/engines/upgrades")
    async def engine_upgrades(engine: str | None = None, check_remote: bool = False):
        if engine is not None and engine not in ENGINES:
            raise HTTPException(404, "Unknown engine")
        return {"plans": await plan_upgrades(config, catalog, engine_name=engine, check_remote=check_remote)}

    @app.get("/api/engines/upgrades/history")
    async def engine_upgrade_history(response: Response):
        response.headers["Cache-Control"] = "no-store"
        try:
            return {"records": await asyncio.to_thread(recent_upgrade_history, config, catalog)}
        except UpgradeError as exc:
            raise HTTPException(409, str(exc), headers={"Cache-Control": "no-store"}) from None

    @app.post("/api/engines/upgrades/apply")
    async def engine_apply(
        body: UpgradeRequest, request: Request, check_remote: bool = False,
    ):
        if body.engine not in ENGINES:
            raise HTTPException(404, "Unknown engine")
        if not body.dry_run:
            _require_local_action(request)
        try:
            return await apply_upgrade(
                body.engine, config, catalog, dry_run=body.dry_run, scheduler=scheduler, check_remote=check_remote,
            )
        except UpgradeError as exc:
            if exc.outcome:
                return JSONResponse({"detail": str(exc), "outcome": exc.outcome}, status_code=409)
            raise HTTPException(409, str(exc)) from None
        except VolumeUnavailableError:
            raise HTTPException(503, "External SSD or cache isolation unavailable") from None
        except (DrainTimeoutError, ModelBusyError) as exc:
            retry_after = _retry_after_header(exc)
            headers = {"Retry-After": retry_after} if retry_after is not None else None
            raise HTTPException(
                409, "Loaded models could not drain for engine maintenance", headers=headers,
            ) from None
        except AdapterOperationError:
            raise HTTPException(502, "Engine could not unload a loaded model") from None

    @app.post("/api/models/{model_id}/load")
    async def load_model(model_id: str):
        _reject_virtual_auto_route(scheduler.get_model(model_id))
        async with scheduler.lease(model_id):
            return {"model_id": model_id, "state": "ready"}

    @app.post("/api/models/{model_id}/unload")
    async def unload_model(model_id: str):
        return {"model_id": model_id, "unloaded": await scheduler.evict_model(model_id)}

    @app.post("/api/memory/evict-all")
    async def evict_all(include_micro: bool = False):
        return {"evicted": await scheduler.evict_all(include_micro=include_micro)}

    @app.post("/api/jobs", status_code=201)
    async def submit_job(request: JobSubmission) -> JobRecord:
        model = scheduler.get_model(request.model_id)
        _reject_virtual_auto_route(model)
        if request.modality is not None and request.modality != model.modality:
            raise HTTPException(422, f"Job modality must be {model.modality}")
        return await enqueue(model, request.payload, request.priority)

    @app.get("/api/jobs")
    async def list_jobs(
        status: JobStatus | None = None, limit: Annotated[int, Query(ge=1, le=1000)] = 50,
    ) -> list[JobRecord]:
        return await jobs.list_jobs(status, limit)

    @app.get("/api/jobs/{job_id}")
    async def get_job(job_id: str) -> JobRecord:
        job = await jobs.get(job_id)
        if job is None:
            raise HTTPException(404, "Job not found")
        return job

    return app


def main() -> None:
    config = load_tarmac_config()
    uvicorn.run(
        create_app(config, load_model_catalog()),
        host=config.server.host,
        port=config.server.port,
        timeout_graceful_shutdown=3,
    )
