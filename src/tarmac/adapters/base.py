from abc import ABC, abstractmethod
from collections.abc import AsyncIterator, Awaitable, Callable
from contextlib import AbstractAsyncContextManager

from tarmac.models import InvokeRequest, InvokeResult, Modality, ModelSpec

ProgressCallback = Callable[[float | None, str | None], Awaitable[None]]


class EngineAdapter(ABC):
    name: str
    supported_modalities: frozenset[Modality]

    @abstractmethod
    async def start(self, model: ModelSpec) -> None:
        """Start a model. On failure, clean up any resources allocated during start."""

    @abstractmethod
    async def stop(self, model: ModelSpec) -> None:
        """Stop a model started by this adapter. Do not stop unmanaged processes."""

    @abstractmethod
    async def health(self, model: ModelSpec) -> bool:
        pass

    @abstractmethod
    async def invoke(
        self, model: ModelSpec, request: InvokeRequest, *, progress: ProgressCallback | None = None,
    ) -> InvokeResult:
        pass

    def stream_invoke(
        self, model: ModelSpec, request: InvokeRequest,
    ) -> AbstractAsyncContextManager[AsyncIterator[bytes]]:
        """Open and validate a chat stream before yielding its SSE body."""
        from tarmac.core.scheduler import AdapterOperationError

        raise AdapterOperationError(f"{model.id}: {self.name} does not support streaming")

    def active_http_port(self, model: ModelSpec) -> int | None:
        """Return the port of a managed or attached HTTP server for this model."""
        return None

    def get_memory_gb(self, model: ModelSpec) -> float:
        return model.est_ram_gb
