import asyncio
import json
import re
from collections.abc import AsyncIterator
from contextlib import AsyncExitStack, aclosing, asynccontextmanager
from dataclasses import dataclass
from pathlib import Path
from urllib.parse import urlsplit
from uuid import uuid4

import httpx
from anyio import CancelScope

from tarmac.adapters._local import LocalAdapter, terminate
from tarmac.adapters.base import ProgressCallback
from tarmac.config import StorageConfig
from tarmac.core.scheduler import (
    AdapterOperationError,
    ContextLengthExceeded,
    IncompleteStream,
)
from tarmac.models import InvokeRequest, InvokeResult, Modality, ModelSpec


@dataclass
class ChatServer:
    url: str
    alias: str
    process: asyncio.subprocess.Process | None = None


# Keep the wire bytes intact while recognizing a terminal SSE event split across reads.
_SSE_EOL = rb"(?:\r\n|\r(?=[^\n])|\n)"
_SSE_DONE = re.compile(rb"[\r\n]data: ?\[DONE\]" + _SSE_EOL * 2)


async def _sse_chunks(response: httpx.Response) -> AsyncIterator[bytes]:
    tail = b"\n"
    try:
        async for chunk in response.aiter_bytes():
            window = tail + chunk
            if done := _SSE_DONE.search(window):
                yield chunk[:done.end() - len(tail)]
                return
            tail = window[-20:]
            yield chunk
        raise IncompleteStream("Upstream SSE stream ended before [DONE]")
    except httpx.RequestError as exc:
        raise RuntimeError(f"Upstream SSE body interrupted ({type(exc).__name__})") from None


def loopback_origin(base_url: str, model: ModelSpec) -> str:
    try:
        url = urlsplit(base_url)
        port = url.port
        if (
            url.scheme in {"http", "https"}
            and url.hostname in {"127.0.0.1", "localhost", "::1"}
            and (port is None or port > 0)
            and url.username is None and url.password is None
            and not url.query and not url.fragment and url.path in {"", "/"}
        ):
            return base_url.rstrip("/")
    except (TypeError, ValueError, AttributeError):
        pass
    raise AdapterOperationError(f"{model.id}: base_url must be a loopback origin")


class ManagedHttpAdapter(LocalAdapter):
    ready_endpoint = "/health"
    include_startup_log = True

    def __init__(self, storage_cfg: StorageConfig):
        super().__init__(storage_cfg)
        self._servers: dict[str, ChatServer] = {}

    def headers(self, model: ModelSpec, server: ChatServer) -> dict[str, str]:
        return {}

    async def _ready(self, model: ModelSpec, server: ChatServer) -> bool:
        if server.process is not None and server.process.returncode is not None:
            return False
        try:
            async with httpx.AsyncClient(trust_env=False, timeout=2) as client:
                response = await client.get(
                    server.url + self.ready_endpoint, headers=self.headers(model, server),
                )
            return response.is_success
        except httpx.RequestError:
            return False

    async def wait_ready(self, model: ModelSpec, server: ChatServer) -> None:
        try:
            async with asyncio.timeout(float(model.engine_config.get("startup_timeout", 180))):
                while not await self._ready(model, server):
                    if server.process is not None and server.process.returncode is not None:
                        raise AdapterOperationError(f"process exited {server.process.returncode}")
                    await asyncio.sleep(0.25)
        except TimeoutError as exc:
            raise AdapterOperationError("readiness probe timed out") from exc

    async def start_managed(
        self, model: ModelSpec, server: ChatServer, args: list[str], **spawn_options,
    ) -> None:
        path = self.output_directory("logs") / f"{self.name}-{server.url.rsplit(':', 1)[1]}-{uuid4()}.log"
        try:
            with path.open("xb") as log:
                server.process = await self.spawn(args, model_id=model.id, stdout=log, stderr=log, **spawn_options)
            await self.wait_ready(model, server)
        except BaseException as exc:
            if server.process is not None:
                await terminate(server.process)
            if isinstance(exc, (OSError, AdapterOperationError)):
                tail = self._log_tail(path) if self.include_startup_log else ""
                raise AdapterOperationError(
                    f"{model.id}: {self.name} at {server.url}: {exc}; log={path}; {tail}"
                ) from exc
            raise
        self._servers[model.id] = server

    @staticmethod
    def _log_tail(path: Path) -> str:
        if not path.is_file():
            return ""
        with path.open("rb") as log:
            log.seek(max(0, log.seek(0, 2) - 1024))
            return log.read().decode(errors="replace").strip()

    async def stop(self, model: ModelSpec) -> None:
        if server := self._servers.get(model.id):
            if server.process is not None:
                await terminate(server.process)
            del self._servers[model.id]

    async def health(self, model: ModelSpec) -> bool:
        server = self._servers.get(model.id)
        return server is not None and await self._ready(model, server)

    def active_http_port(self, model: ModelSpec) -> int | None:
        server = self._servers.get(model.id)
        if server is None or (server.process is not None and server.process.returncode is not None):
            return None
        url = urlsplit(server.url)
        return url.port or (443 if url.scheme == "https" else 80)


class ChatAdapter(ManagedHttpAdapter):
    supported_modalities = frozenset({Modality.LLM, Modality.VLM})

    def _chat_server(self, model: ModelSpec) -> ChatServer:
        server = self._servers.get(model.id)
        if server is None:
            raise AdapterOperationError(f"{model.id}: {self.name} model is not loaded")
        return server

    def _request_model(self, model: ModelSpec, request: InvokeRequest, server: ChatServer) -> str:
        if (
            model.engine == "splash"
            and not model.engine_config.get("managed", False)
            and request.chat_alias in model.engine_config.get("client_aliases", [])
        ):
            return request.chat_alias
        return server.alias

    async def _chat_error(self, model: ModelSpec, response: httpx.Response) -> AdapterOperationError:
        if response.status_code == 400:
            # Only pass through token counts from the known engine message.
            body = bytearray()
            async for chunk in response.aiter_bytes():
                if len(body) + len(chunk) > 4096:
                    break
                body.extend(chunk)
            else:
                try:
                    data = json.loads(body)
                except (ValueError, UnicodeDecodeError):
                    data = None
                if isinstance(data, dict):
                    error = data.get("error")
                    detail = error.get("message") if isinstance(error, dict) else data.get("detail")
                    match = re.fullmatch(
                        r"Prompt too long: (\d+) tokens exceeds max context window of (\d+) tokens",
                        detail if isinstance(detail, str) else "",
                    )
                    if match:
                        used, limit = match.groups()
                        return ContextLengthExceeded(
                            f"{model.id}: input exceeds the context window ({used} > {limit} tokens). "
                            "请压缩对话和工具结果，为回复预留空间后重试。", upstream_status=400,
                        )
        return AdapterOperationError(
            f"{model.id}: {self.name} chat returned HTTP {response.status_code}",
            upstream_status=response.status_code,
        )

    async def invoke(
        self, model: ModelSpec, request: InvokeRequest, *, progress: ProgressCallback | None = None,
    ) -> InvokeResult:
        server = self._chat_server(model)
        payload = request.payload | {"model": self._request_model(model, request, server)}
        if payload.get("stream"):
            raise AdapterOperationError(f"{model.id}: use the streaming chat endpoint")
        if progress:
            await progress(None, "generating")
        try:
            async with httpx.AsyncClient(trust_env=False, timeout=300) as client:
                response = await client.post(
                    server.url + "/v1/chat/completions", json=payload,
                    headers=self.headers(model, server),
                )
                if not response.is_success:
                    raise await self._chat_error(model, response)
                return InvokeResult(data=response.json())
        except (httpx.RequestError, ValueError) as exc:
            raise AdapterOperationError(
                f"{model.id}: {self.name} chat failed at {server.url} ({type(exc).__name__})"
            ) from None

    @asynccontextmanager
    async def stream_invoke(self, model: ModelSpec, request: InvokeRequest) -> AsyncIterator[AsyncIterator[bytes]]:
        server = self._chat_server(model)
        payload = request.payload | {"model": self._request_model(model, request, server), "stream": True}
        stack = AsyncExitStack()
        try:
            try:
                client = await stack.enter_async_context(httpx.AsyncClient(trust_env=False, timeout=300))
                response = await stack.enter_async_context(client.stream(
                    "POST", server.url + "/v1/chat/completions", json=payload,
                    headers=self.headers(model, server),
                ))
            except (httpx.RequestError, ValueError) as exc:
                raise AdapterOperationError(
                    f"{model.id}: {self.name} stream failed at {server.url} ({type(exc).__name__})"
                ) from None
            if not response.is_success:
                raise await self._chat_error(model, response)
            if response.headers.get("content-type", "").partition(";")[0].strip().lower() != "text/event-stream":
                raise AdapterOperationError(f"{model.id}: {self.name} returned a non-SSE chat response")
            yield await stack.enter_async_context(aclosing(_sse_chunks(response)))
        finally:
            with CancelScope(shield=True):
                await stack.aclose()
