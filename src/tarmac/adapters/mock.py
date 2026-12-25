import asyncio
import io
import json
import time
import wave
from collections.abc import AsyncIterator
from contextlib import aclosing, asynccontextmanager
from typing import Literal
from uuid import uuid4

from tarmac.adapters.base import EngineAdapter, ProgressCallback
from tarmac.adapters.registry import AdapterRegistry
from tarmac.models import InvokeRequest, InvokeResult, Modality, ModelCatalog, ModelSpec


def _silent_wav() -> bytes:
    output = io.BytesIO()
    with wave.open(output, "wb") as audio:
        audio.setparams((1, 2, 8000, 0, "NONE", "not compressed"))
        audio.writeframes(bytes(1600))
    return output.getvalue()


class MockAdapter(EngineAdapter):
    supported_modalities = frozenset(Modality)

    def __init__(
        self, name: str = "mock", *, start_latency: float = 0, stop_latency: float = 0,
        invoke_latency: float = 0, failure_mode: Literal["start", "stop", "invoke"] | None = None,
    ):
        self.name = name
        self.start_latency = start_latency
        self.stop_latency = stop_latency
        self.invoke_latency = invoke_latency
        self.failure_mode = failure_mode
        self.loaded: set[str] = set()
        self.lifecycle_log: list[tuple[str, str]] = []
        self.invocation_log: list[InvokeRequest] = []

    async def _run(self, stage: str, latency: float) -> None:
        if latency:
            await asyncio.sleep(latency)
        if self.failure_mode == stage:
            raise RuntimeError(f"Mock {stage} failed")

    async def start(self, model: ModelSpec) -> None:
        await self._run("start", self.start_latency)
        self.loaded.add(model.id)
        self.lifecycle_log.append(("start", model.id))

    async def stop(self, model: ModelSpec) -> None:
        await self._run("stop", self.stop_latency)
        self.loaded.discard(model.id)
        self.lifecycle_log.append(("stop", model.id))

    async def health(self, model: ModelSpec) -> bool:
        return model.id in self.loaded

    async def invoke(
        self, model: ModelSpec, request: InvokeRequest, *, progress: ProgressCallback | None = None,
    ) -> InvokeResult:
        if model.id not in self.loaded:
            raise RuntimeError("Mock model must be loaded")
        self.invocation_log.append(request)
        if progress:
            await progress(0.5, "mock inference")
        await self._run("invoke", self.invoke_latency)
        if model.modality == Modality.TTS:
            return InvokeResult(data={"audio": _silent_wav(), "media_type": "audio/wav"})
        data = {
            Modality.LLM: {"text": f"Mock response from {model.id}"},
            Modality.VLM: {"text": f"Mock response from {model.id}"},
            Modality.IMAGE: {"data": [{
                "b64_json": "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGNQKDgAAAIEAVHqHS4xAAAAAElFTkSuQmCC"
            }]},
            Modality.ASR: {"text": "Mock transcription"},
            Modality.OCR: {"text": "Mock OCR"},
        }
        return InvokeResult(data=data.get(model.modality, {"mock": True}))

    @asynccontextmanager
    async def stream_invoke(self, model: ModelSpec, request: InvokeRequest) -> AsyncIterator[AsyncIterator[bytes]]:
        if model.modality not in {Modality.LLM, Modality.VLM}:
            super().stream_invoke(model, request)
        result = await self.invoke(model, request)
        metadata = {
            "id": f"chatcmpl-{uuid4().hex}", "object": "chat.completion.chunk",
            "created": int(time.time()), "model": model.id,
        }

        async def chunks() -> AsyncIterator[bytes]:
            for delta, reason in [
                ({"role": "assistant", "content": result.data["text"]}, None), ({}, "stop"),
            ]:
                frame = metadata | {"choices": [{"index": 0, "delta": delta, "finish_reason": reason}]}
                yield f"data: {json.dumps(frame)}\n\n".encode()
            yield b"data: [DONE]\n\n"

        async with aclosing(chunks()) as body:
            yield body


def mock_registry(catalog: ModelCatalog) -> AdapterRegistry:
    registry = AdapterRegistry()
    for engine in sorted({model.engine for model in catalog.models}):
        registry.register(MockAdapter(engine))
    return registry
