import asyncio
import logging
import math
import time
from collections.abc import AsyncIterator, Callable, Coroutine
from contextlib import AsyncExitStack, aclosing, asynccontextmanager, nullcontext
from contextvars import ContextVar
from dataclasses import dataclass
from datetime import datetime
from typing import Any, Literal
from uuid import UUID, uuid4

from anyio import CancelScope

from tarmac.adapters.base import EngineAdapter, ProgressCallback
from tarmac.adapters.registry import AdapterRegistry, AdapterUnavailableError
from tarmac.config import MemoryConfig
from tarmac.core import managed
from tarmac.core.activity import ActivityBoard
from tarmac.core.external import (
    ExternalServiceStatus,
    attachment,
    probe_external_engines,
    probe_targets,
)
from tarmac.core.memory import probe_memory
from tarmac.core.parameters import apply_defaults, recommendation
from tarmac.core.process_probe import process_snapshot
from tarmac.core.reclaim import reclaim_services
from tarmac.core.volume import VolumeGuard, VolumeUnavailableError
from tarmac.models import (
    InvokeRequest,
    InvokeResult,
    LeaseHandle,
    LoadedSlot,
    MemorySnapshot,
    Modality,
    ModelCatalog,
    ModelSpec,
    ResidencyTier,
    SlotState,
)

logger = logging.getLogger(__name__)
schedule_log = logging.getLogger("uvicorn.error")
request_source = ContextVar("tarmac_request_source", default="local")
MICRO, WARM, EXCLUSIVE = ResidencyTier


def log_schedule(message, *args):
    schedule_log.info("%s priority " + message, datetime.now().astimezone().isoformat(timespec="milliseconds"), *args)


class SchedulerError(RuntimeError):
    pass


class ModelNotFoundError(SchedulerError):
    pass


class MemoryBudgetError(SchedulerError):
    def __init__(self, message):
        super().__init__(message)
        self.blockers = []
        self.guidance = "Unload an idle Tarmac slot or release an external model, then retry."

    def add_blockers(self, services, processes):
        measured = [p for p in [*services, *processes] if p.footprint_gb is not None]
        for p in sorted(measured, key=lambda p: p.footprint_gb, reverse=True)[:5]:
            conflict = isinstance(p, ExternalServiceStatus) and p.residency == "port_conflict"
            name = (p.cmdline_summary or p.process_name) if conflict else p.name
            self.blockers.append({"name": name, "pid": p.pid, "footprint_gb": p.footprint_gb})

    def __str__(self):
        top = ", ".join(f"{p['name']} (PID {p['pid']}, {p['footprint_gb']:.1f} GiB)" for p in self.blockers)
        detail = f" Top memory users: {top}." if top else ""
        return f"{super().__str__()}.{detail} {self.guidance}"


DEFAULT_BUSY_RETRY_AFTER_SEC = 5
DEFAULT_DRAIN_TIMEOUT_RETRY_AFTER_SEC = 15
MAX_RETRY_AFTER_SEC = 60


class DrainTimeoutError(SchedulerError):
    default_retry_after: int = DEFAULT_DRAIN_TIMEOUT_RETRY_AFTER_SEC

    def __init__(self, message: str, *, retry_after: float | None = None):
        super().__init__(message)
        self.retry_after = retry_after


class ModelBusyError(SchedulerError):
    default_retry_after: int = DEFAULT_BUSY_RETRY_AFTER_SEC

    def __init__(self, message: str, *, retry_after: float | None = None):
        super().__init__(message)
        self.retry_after = retry_after


class AdapterOperationError(SchedulerError):
    def __init__(self, message, *, upstream_status=None):
        super().__init__(message)
        self.upstream_status = upstream_status



class ContextLengthExceeded(AdapterOperationError):
    """The engine counted a prompt larger than its context window."""


class IncompleteStream(RuntimeError):
    pass


class AdapterBusyError(AdapterOperationError, ModelBusyError):
    default_retry_after: int = DEFAULT_BUSY_RETRY_AFTER_SEC

    def __init__(
        self,
        message: str,
        *,
        upstream_status: int | None = None,
        retry_after: float | None = None,
    ):
        AdapterOperationError.__init__(self, message, upstream_status=upstream_status)
        self.retry_after = retry_after


_MAX_PREFILL_WARM_PER_MODEL = 256
_PREFILL_STRIP_KEYS = frozenset({"max_completion_tokens", "stream_options"})
_PREFILL_BUDGET_KEYS = frozenset({"max_tokens", "max_completion_tokens", "stream", "stream_options"})


def prepare_prefill_payload(model: ModelSpec, raw_payload: dict[str, Any]) -> dict[str, Any]:
    """Apply non-budget model request_defaults and force single-token non-streaming execution."""
    payload = {
        key: value
        for key, value in raw_payload.items()
        if key not in _PREFILL_STRIP_KEYS
    }
    raw_defaults = model.engine_config.get("request_defaults")
    if isinstance(raw_defaults, dict):
        for key, value in raw_defaults.items():
            if key not in _PREFILL_BUDGET_KEYS and payload.get(key) is None:
                payload[key] = value
    payload["max_tokens"] = 1
    payload["stream"] = False
    return payload


@dataclass
class _PrefillEntry:
    task: asyncio.Task[InvokeResult]
    source: str
    cleanup: Callable[[], None]
    preempt_reason: str | None = None


@dataclass(frozen=True)
class PrefillOutcome:
    status: Literal["warmed", "skipped", "preempted"]
    model_id: str
    reason: str | None = None
    prefix_hash: str | None = None
    ttl_sec: float | None = None
    duration_ms: float | None = None
    prompt_tokens: int | None = None

    def to_response(self) -> dict[str, Any]:
        body: dict[str, Any] = {"status": self.status, "model": self.model_id}
        if self.reason is not None:
            body["reason"] = self.reason
        if self.prefix_hash is not None:
            body["prefix_hash"] = self.prefix_hash
        if self.ttl_sec is not None:
            body["ttl_sec"] = self.ttl_sec
        if self.duration_ms is not None:
            body["duration_ms"] = self.duration_ms
        if self.prompt_tokens is not None:
            body["prompt_tokens"] = self.prompt_tokens
        return body


def _extract_prompt_tokens(data: object) -> int | None:
    if not isinstance(data, dict):
        return None
    usage = data.get("usage")
    if isinstance(usage, dict):
        value = usage.get("prompt_tokens")
        if type(value) is int and value >= 0:
            return value
    timings = data.get("timings")
    if isinstance(timings, dict):
        value = timings.get("prompt_n")
        if type(value) is int and value >= 0:
            return value
    return None


class MemoryLeaseScheduler:
    def __init__(
        self, config: MemoryConfig, catalog: ModelCatalog, adapters: AdapterRegistry,
        volume_guard: VolumeGuard, memory_probe: Callable[[], MemorySnapshot] = probe_memory,
        *, clock: Callable[[], float] = time.monotonic,
    ):
        self.incidents = None
        self._readmit = set()
        self.config = config
        self.models = {model.id: model for model in catalog.models}
        self.adapters = adapters
        self.volume_guard = volume_guard
        self.memory_probe = memory_probe
        self.clock = clock
        # Scheduler state belongs to one asyncio event loop. Lifecycle operations
        # serialize across awaits; ready leases and releases use synchronous mutations.
        self._transition = asyncio.Lock()
        self._maintenance_engines: set[str] = set()
        self.activity = ActivityBoard()
        self._slots: dict[str, LoadedSlot] = {}
        self._leases: dict[UUID, str] = {}
        self._prefill_tasks: dict[str, _PrefillEntry] = {}
        self._prefill_warm: dict[str, dict[str, float]] = {}
        self._background_task: asyncio.Task | None = None
        self._background_kind = None
        self._background_model = None
        self._background_source = None
        self.foreground_epoch = 0
        self._quiet_until = -math.inf
        self._admitting = 0
        self._probe_lock = asyncio.Lock()
        self._external_cache = None
        self.unmanaged_processes = []
        self._reaper: asyncio.Task | None = None

    def get_model(self, model_id: str) -> ModelSpec:
        try:
            return self.models[model_id]
        except KeyError:
            raise ModelNotFoundError(f"Unknown model: {model_id}") from None

    def _ready_lease(self, model_id: str) -> LeaseHandle | None:
        slot = self._slots.get(model_id)
        if slot is None or slot.state != SlotState.READY or model_id in self._readmit:
            return None
        if asyncio.current_task() is not self._background_task:
            slot.background_owned = False
        lease = LeaseHandle(id=uuid4(), model_id=model_id, source=request_source.get())
        self._leases[lease.id] = model_id
        slot.active_requests += 1
        slot.last_used_at = self.clock()
        slot.drain_event.clear()
        return lease

    async def _require_volume(self, model: ModelSpec) -> None:
        if model.requires_external_ssd:
            if model.source and model.path.is_relative_to("/Volumes") and not model.path.exists():
                raise VolumeUnavailableError(f"Model volume or file unavailable: {model.path}")
            volume = await asyncio.to_thread(self.volume_guard.status)
            if not volume.healthy:
                raise VolumeUnavailableError(volume.message)

    @asynccontextmanager
    async def foreground(self, model_id, reason):
        self.foreground_epoch += 1
        self._admitting += 1
        page = self._background_task
        try:
            if page is not None and not page.done():
                if not page.cancelling():
                    log_schedule("yield source=%s model=%s to_source=%s to_model=%s reason=%s",
                                      self._background_source, self._background_model, request_source.get(), model_id, reason)
                    page.cancel()
                await asyncio.wait({page})  # wait for upstream close and lease release
            await self._cancel_all_prefills(reason="interactive_request")
            yield
        finally:
            self._admitting -= 1
            self._quiet_until = self.clock() + self.config.foreground_grace_sec

    async def acquire(self, model_id: str) -> LeaseHandle:
        model = self.get_model(model_id)
        if model.engine == "auto_route":
            raise AdapterUnavailableError(
                f"Virtual auto_route model {model.id} is only supported by /v1/chat/completions"
            )
        background = asyncio.current_task() is self._background_task
        reservation = nullcontext() if background else self.foreground(model_id, "admission")
        async with reservation, self._observe(model, "admission"):
            lease = await self._acquire(model)
            log_schedule("admit source=%s model=%s class=%s", request_source.get(), model_id,
                              self._background_kind if background else "foreground")
            return lease

    def background_reason(self, memory, queued, gpu_busy, model_id=None) -> str:
        if self._admitting:
            return "inference"
        if self._background_task is not None and not self._background_task.done():
            return self._background_kind
        if self._leases:
            return "inference"
        if any(not entry.task.done() for entry in self._prefill_tasks.values()):
            return "prefill"
        if queued:
            return "queue"
        if self.clock() < self._quiet_until:
            return "foreground_grace"
        if self._transition.locked() or self._maintenance_engines:
            return "transition"
        if memory.pressure_level not in {"normal", "warn"}:
            return "memory"
        if model_id in self.models and model_id not in self._slots:
            model = self.models[model_id]
            allocation = self.adapters.get(model.engine).get_memory_gb(model)
            try:
                victims = self._plan_evictions(model, allocation)
            except MemoryBudgetError:
                # Admission reports permanent configuration errors to the caller.
                victims = []
            if any(not slot.background_owned for slot in victims):
                return "foreground_resident"
        return "gpu" if gpu_busy else "idle"

    async def run_background(self, kind, request, memory, queued, gpu_busy, *, epoch=None):
        reason = self.background_reason(memory, queued, gpu_busy, request.model_id)
        if epoch is not None and self.foreground_epoch != epoch:
            reason = "foreground_arrival"
        if reason != "idle":
            raise ModelBusyError(f"Background inference deferred: {reason}")
        # Check and reserve before yielding the loop. Ordinary acquisitions preempt only this task.
        self._background_kind = kind
        self._background_model = request.model_id
        self._background_source = request_source.get()
        page = self._background_task = asyncio.create_task(self.invoke(request))
        try:
            return await page
        except asyncio.CancelledError:
            if asyncio.current_task().cancelling():
                raise
            raise ModelBusyError("Background inference deferred: inference") from None
        finally:
            if self._background_task is page:
                self._background_task = None
                self._background_kind = None
                self._background_model = self._background_source = None

    @asynccontextmanager
    async def _observe(self, model, phase):
        journal = self.incidents.observe(model, phase) if self.incidents else nullcontext()
        async with journal:
            try:
                yield
            except AdapterOperationError as exc:
                if exc.upstream_status == 507 and model.id in self._slots:
                    self._readmit.add(model.id)
                raise

    async def _acquire(self, model):
        model_id = model.id
        if model.est_ram_gb > self.config.hard_budget_gb:
            raise MemoryBudgetError(f"{model.id} exceeds the {self.config.hard_budget_gb:g} GiB hard budget")
        await self._require_volume(model)
        if model.engine in self._maintenance_engines:
            raise ModelBusyError(f"Engine maintenance in progress: {model.engine}")
        background = asyncio.current_task() is self._background_task
        async with self._transition:
            if self.models.get(model_id) != model:
                raise ModelBusyError("Catalog changed during admission; retry")
            await self._require_volume(model)
            if model.engine in self._maintenance_engines:
                raise ModelBusyError(f"Engine maintenance in progress: {model.engine}")
            await self._cancel_all_prefills(
                reason="background_request" if background else "interactive_request",
            )
            handoffs = [s for s in self._slots.values() if s.background_owned and s.model.id != model_id] if not background else []
            lease = None if handoffs else self._ready_lease(model_id)
            if lease is not None:
                return lease
            if model_id in self._readmit:
                if background and not self._slots[model_id].background_owned:
                    raise ModelBusyError("Background inference deferred: foreground_resident")
                await self._evict(self._slots[model_id])
                if self.incidents:
                    await self.incidents.action(model, model, "readmit_after_507")
            adapter = self.adapters.get(model.engine)
            if model.modality not in adapter.supported_modalities:
                raise AdapterUnavailableError(f"{model.engine} does not support {model.modality}")
            allocation = adapter.get_memory_gb(model)
            target = attachment(model)
            services = []
            if model.tier != MICRO or target:
                services = await self.external_services(fresh=target is not None)
            incremental = allocation
            if target:
                if (target[0] == "Splash" and target[1] not in self.active_http_ports()
                        and not any(s.port == target[1] for s in services)):
                    raise AdapterOperationError(f"{model_id}: attached Splash unavailable on port {target[1]}")
                for service in services:
                    if service.port != target[1]:
                        continue
                    if service.residency == "port_conflict" or service.name != target[0]:
                        raise AdapterOperationError(f"{model_id}: port {service.port} belongs to "
                                                    f"{service.cmdline_summary} (PID {service.pid})")
                    if service.pid is None:
                        raise AdapterOperationError(f"{model_id}: cannot verify listener on port {service.port}")
                    if service.residency == "loaded" and target[2] in service.loaded_models:
                        incremental = 0
            loaded = [f"{s.name} :{s.port}" for s in services if s.residency == "loaded"]
            if model.tier != MICRO:
                loaded.extend(f"{p.name} PID {p.pid}" for p in self.unmanaged_processes)
            if loaded:
                logger.warning("Unmanaged local models are loaded while acquiring %s: %s", model_id, ", ".join(loaded))
            try:
                for slot in handoffs:
                    await self._evict(slot)
                    log_schedule("release source=%s model=%s previous=%s reason=background_handoff",
                                      request_source.get(), model.id, slot.model.id)
                lease = self._ready_lease(model_id)
                if lease is not None:
                    return lease
                victims = self._plan_evictions(model, allocation)
                occupied = sum(s.footprint_gb or 0 for s in services
                               if s.category == "cooperative" and s.residency != "idle"
                               and not (target and s.port == target[1]))
                remaining = sum(s.allocated_gb for s in self._slots.values() if s not in victims)
                if occupied and remaining + allocation + occupied > self.config.hard_budget_gb:
                    raise MemoryBudgetError(f"Cooperative sessions reserve {occupied:.1f} GiB")
                if background and any(not slot.background_owned for slot in victims):
                    raise ModelBusyError("Background inference deferred: foreground_resident")
                for victim in victims:
                    await self._evict(victim)
                if model.tier != MICRO and incremental:
                    await self._coordinate_idle_weights(model, allocation)
                    await self._apply_memory_history(model, incremental)
                if self.config.enforce_live_pressure and model.tier != MICRO:
                    snapshot = await asyncio.to_thread(self.memory_probe)
                    wired_limit = snapshot.total_gb * 0.92
                    if (
                        snapshot.pressure_level == "critical"
                        or snapshot.wired_gb + incremental > wired_limit
                        or snapshot.swap_used_gb >= self.config.swap_hard_limit_gb
                    ):
                        raise MemoryBudgetError(
                            f"{model_id} requires {incremental:.1f} additional GiB; "
                            f"pressure={snapshot.pressure_level}, wired={snapshot.wired_gb:.1f} GiB "
                            f"(limit {wired_limit:.1f}), swap={snapshot.swap_used_gb:.1f} GiB "
                            f"(limit {self.config.swap_hard_limit_gb:.1f})"
                        )
            except MemoryBudgetError as exc:
                if model.tier == MICRO:
                    services = await self.external_services()
                exc.add_blockers(services, self.unmanaged_processes)
                raise
            await self._require_volume(model)
            await self._finish_transition(self._load(model, adapter, allocation, background))
            lease = self._ready_lease(model_id)
            assert lease is not None
            return lease

    async def _apply_memory_history(self, model, incremental):
        idle = sorted(
            (s for s in self._slots.values() if self._slot_is_idle_or_prefill_only(s) and s.model.tier != MICRO),
            key=lambda slot: slot.last_used_at,
        )
        if not idle or not self.incidents or not await self.incidents.had_memory_failure(model.id):
            return
        for slot in idle:
            memory = await asyncio.to_thread(self.memory_probe)
            if memory.available_gb >= incremental:
                return
            if self._slot_is_idle_or_prefill_only(slot):
                if asyncio.current_task() is self._background_task and not slot.background_owned:
                    raise ModelBusyError("Background inference deferred: foreground_resident")
                logger.info("Recent upstream memory refusal for %s: releasing idle %s", model.id, slot.model.id)
                await self._evict(slot)
                await self.incidents.action(model, slot.model, "evict_for_memory_history")

    async def _coordinate_idle_weights(self, model, allocation):
        # Attached services may retain their weights after their logical slot is gone.
        # Also covers a request made directly to the same registered Splash service.
        remaining = sum(slot.allocated_gb for slot in self._slots.values())
        for other in self.models.values():
            if not other.engine_config.get("coordinate_idle_weights") or other.id == model.id:
                continue
            target = attachment(other)
            if not target or target[0] != "Splash" or target == attachment(model) or other.id in self._slots:
                continue
            if (model.tier != EXCLUSIVE
                    and remaining + allocation + other.est_ram_gb <= self.config.soft_budget_gb):
                continue
            services = await self.external_services(fresh=True)
            service = next((s for s in services if (s.name, s.port) == target[:2]), None)
            if not service or service.residency == "idle":
                continue
            if asyncio.current_task() is self._background_task:
                raise ModelBusyError("Background inference deferred: external_resident")
            if service.residency != "loaded" or target[2] not in service.loaded_models or not service.pid:
                raise MemoryBudgetError(f"Cannot confirm weight residency of {other.id} on port {target[1]}")
            _, keys = probe_targets(self.models.values())
            try:
                actions = await reclaim_services([service], keys, False)
            finally:
                self._external_cache = None
            if any(a.get("http_status") in (409, 503) for a in actions):
                raise ModelBusyError(f"{other.id} is busy releasing weights for {model.id}")
            if not actions or actions[0]["status"] != "requested":
                raise MemoryBudgetError(f"Could not confirm weight release for {other.id}")
            if self.incidents:
                await self.incidents.action(model, other, "release_idle_weights")
            logger.info("Released idle weights of %s before loading %s", other.id, model.id)

    def _plan_evictions(self, model: ModelSpec, allocation: float) -> list[LoadedSlot]:
        cfg = self.config
        limit = {MICRO: cfg.micro_budget_gb, WARM: cfg.soft_budget_gb, EXCLUSIVE: cfg.hard_budget_gb}[model.tier]
        if not math.isfinite(allocation) or not 0 < allocation <= limit:
            raise MemoryBudgetError(f"Allocation for {model.id} exceeds its {limit:g} GiB tier limit")

        slots = sorted(
            self._slots.values(),
            key=lambda slot: ({EXCLUSIVE: 0, WARM: 1, MICRO: 2}[slot.model.tier], slot.last_used_at),
        )
        micro = sum(slot.allocated_gb for slot in slots if slot.model.tier == MICRO)
        total = allocation + sum(slot.allocated_gb for slot in slots)
        if model.tier == MICRO:
            if micro + allocation > cfg.micro_budget_gb or total > cfg.hard_budget_gb:
                raise MemoryBudgetError(f"Insufficient memory for micro model {model.id}")
            return []

        victims = []
        for slot in slots:
            if slot.model.tier == MICRO:
                break
            if model.tier == WARM and total <= cfg.soft_budget_gb:
                break
            victims.append(slot)
            total -= slot.allocated_gb
        for slot in slots:
            if total <= cfg.hard_budget_gb:
                break
            if slot.model.tier == MICRO and slot.model.policy != "pinned_coop":
                victims.append(slot)
                total -= slot.allocated_gb
        if total > cfg.hard_budget_gb:
            raise MemoryBudgetError(f"Pinned services leave insufficient budget for {model.id}")
        if model.tier == WARM and total > cfg.soft_budget_gb:
            raise MemoryBudgetError(f"Insufficient soft-budget memory for warm model {model.id}")
        return victims

    @staticmethod
    async def _finish_transition(operation: Coroutine[None, None, None]) -> None:
        # Keep the transition lock held until engine I/O and its state update finish.
        task = asyncio.create_task(operation)
        try:
            await asyncio.shield(task)
        except asyncio.CancelledError:
            with CancelScope(shield=True):
                while not task.done():
                    try:
                        await asyncio.shield(task)
                    except asyncio.CancelledError:
                        continue
                    except Exception:  # noqa: BLE001 - the completed transition is logged below.
                        break
            if not task.cancelled() and task.exception() is not None:
                logger.warning("Adapter operation failed during cancellation", exc_info=task.exception())
            raise

    async def _load(self, model: ModelSpec, adapter: EngineAdapter, allocation: float, background=False) -> None:
        slot = LoadedSlot(model=model, allocated_gb=allocation, last_used_at=self.clock(), background_owned=background)
        self._slots[model.id] = slot
        try:
            await adapter.start(model)
        except BaseException as exc:
            del self._slots[model.id]
            if isinstance(exc, (AdapterOperationError, VolumeUnavailableError)):
                raise
            if isinstance(exc, Exception):
                raise AdapterOperationError(f"Failed to start {model.id}: {exc}") from exc
            raise
        slot.loaded_at = slot.last_used_at = self.clock()
        slot.state = SlotState.READY

    async def release(self, lease: LeaseHandle) -> None:
        if self._leases.get(lease.id) != lease.model_id:
            return
        del self._leases[lease.id]
        slot = self._slots[lease.model_id]
        slot.active_requests -= 1
        slot.last_used_at = self.clock()
        if asyncio.current_task() is not self._background_task:
            self._quiet_until = self.clock() + self.config.foreground_grace_sec
        log_schedule("lease_end source=%s model=%s", lease.source, lease.model_id)
        if slot.active_requests == 0:
            slot.drain_event.set()

    @asynccontextmanager
    async def lease(self, model_id: str) -> AsyncIterator[LeaseHandle]:
        lease = await self.acquire(model_id)
        try:
            yield lease
        finally:
            await self.release(lease)

    async def _apply_parameters(self, model: ModelSpec, request: InvokeRequest) -> InvokeRequest:
        defaults = model.engine_config.get("request_defaults", {})
        if not defaults:
            return request
        if (model.engine_config.get("working_context") and request.payload.get("max_tokens") is None
                and request.payload.get("max_completion_tokens") is None):
            memory = await asyncio.to_thread(self.memory_probe)
            defaults = recommendation(model, memory.pressure_level)["defaults"]
        return apply_defaults(request, defaults)

    @asynccontextmanager
    async def inference_lease(self, model, request, *, streaming: bool = False):
        with self.activity.track(model, request.payload, streaming=streaming) as task:
            async with self.lease(model.id) as lease:
                task["state"] = "running"
                meter = self.activity.start_meter(task["id"])
                yield lease, meter

    async def invoke(
        self, request: InvokeRequest, *, progress: ProgressCallback | None = None,
    ) -> InvokeResult:
        model = self.get_model(request.model_id)
        if model.policy == "background" and asyncio.current_task() is not self._background_task:
            return await self.run_background("text", request, await asyncio.to_thread(self.memory_probe), 0, False)
        async with self.inference_lease(model, request, streaming=False) as (_lease, meter), self._observe(model, "inference"):
            adapter = self.adapters.get(model.engine)
            try:
                request = await self._apply_parameters(model, request)
                if progress is None:
                    result = await adapter.invoke(model, request)
                else:
                    result = await adapter.invoke(model, request, progress=progress)
                if meter is not None and isinstance(result.data, dict):
                    meter.observe_response(result.data)
                return result
            except (AdapterOperationError, VolumeUnavailableError):
                raise
            except Exception as exc:
                raise AdapterOperationError(f"Failed to invoke {model.id}: {exc}") from exc

    @asynccontextmanager
    async def stream_invoke(self, request: InvokeRequest) -> AsyncIterator[AsyncIterator[bytes]]:
        model = self.get_model(request.model_id)
        if model.policy == "background" and asyncio.current_task() is not self._background_task:
            memory = await asyncio.to_thread(self.memory_probe)
            reason = self.background_reason(memory, 0, False, model.id)
            if reason != "idle":
                raise ModelBusyError(f"Background stream deferred: {reason}")
            self._background_task = asyncio.current_task()
            self._background_kind, self._background_model = "text", model.id
            self._background_source = request_source.get()
            try:
                async with self.stream_invoke(request) as stream:
                    yield stream
            finally:
                self._background_task = self._background_kind = None
                self._background_model = self._background_source = None
            return
        # The lease outlives the entire ASGI response, including stalled sends and disconnects.
        async with self.inference_lease(model, request, streaming=True) as (_lease, meter), AsyncExitStack() as upstream:
            adapter = self.adapters.get(model.engine)
            async with self._observe(model, "stream_open"):
                try:
                    request = await self._apply_parameters(model, request)
                    body = await upstream.enter_async_context(adapter.stream_invoke(model, request))
                except (AdapterOperationError, VolumeUnavailableError):
                    raise
                except Exception as exc:  # noqa: BLE001 - adapter errors must not expose upstream internals.
                    raise AdapterOperationError(
                        f"Failed to open {model.id} stream ({type(exc).__name__})"
                    ) from None
            async def chunks():
                try:
                    async with self._observe(model, "stream"):
                        async for chunk in body:
                            if meter is not None:
                                meter.feed_bytes(chunk)
                            yield chunk
                    if meter is not None:
                        meter.mark_completed()
                except IncompleteStream:
                    if meter is not None:
                        meter.abort()
                    # Preserve EOF on the wire. Clients can detect the missing terminal frame.
                    return

            yield await upstream.enter_async_context(aclosing(chunks()))

    def _has_active_prefill(self, model_id: str) -> bool:
        entry = self._prefill_tasks.get(model_id)
        return entry is not None and not entry.task.done()

    def _slot_is_idle_or_prefill_only(self, slot: LoadedSlot) -> bool:
        return slot.active_requests == 0 or (
            slot.active_requests == 1 and self._has_active_prefill(slot.model.id)
        )

    async def cancel_prefill(self, model_id: str, *, reason: str = "interactive_request") -> bool:
        entry = self._prefill_tasks.get(model_id)
        if entry is None:
            return False
        if entry.task.done():
            entry.cleanup()
            return False
        if entry.preempt_reason is None:
            entry.preempt_reason = reason
        if not entry.task.cancelling():
            log_schedule(
                "preempt_prefill source=%s model=%s to_source=%s reason=%s",
                entry.source, model_id, request_source.get(), reason,
            )
            entry.task.cancel()
        await asyncio.wait({entry.task})
        entry.cleanup()
        return True

    async def _cancel_all_prefills(self, *, reason: str = "interactive_request") -> None:
        for mid in list(self._prefill_tasks):
            await self.cancel_prefill(mid, reason=reason)

    def prefill_skip_reason(
        self, model_id: str, prefix_digest: str | None = None, ttl_sec: float = 60.0,
    ) -> str | None:
        slot = self._slots.get(model_id)
        if slot is None or slot.state != SlotState.READY or model_id in self._readmit:
            return "model_not_loaded"
        if (
            slot.active_requests > 0
            or self._admitting > 0
            or bool(self._leases)
            or (self._background_task is not None and not self._background_task.done())
            or self._transition.locked()
            or slot.model.engine in self._maintenance_engines
            or self._has_active_prefill(model_id)
        ):
            return "slot_busy"
        if prefix_digest is not None and ttl_sec > 0:
            warmed_at = self._prefill_warm.get(model_id, {}).get(prefix_digest)
            if warmed_at is not None and self.clock() - warmed_at < ttl_sec:
                return "already_warm"
        return None

    def _record_prefill_warm(self, model_id: str, prefix_digest: str) -> None:
        if model_id not in self._slots:
            return
        bucket = self._prefill_warm.setdefault(model_id, {})
        bucket.pop(prefix_digest, None)
        bucket[prefix_digest] = self.clock()
        while len(bucket) > _MAX_PREFILL_WARM_PER_MODEL:
            bucket.pop(next(iter(bucket)))

    async def speculative_prefill(
        self,
        request: InvokeRequest,
        *,
        prefix_digest: str,
        ttl_sec: float = 60.0,
        source: str = "speculative-prefill",
    ) -> PrefillOutcome:
        model = self.get_model(request.model_id)
        skip = self.prefill_skip_reason(model.id, prefix_digest, ttl_sec)
        if skip is not None:
            return PrefillOutcome(
                status="skipped",
                reason=skip,
                model_id=model.id,
                prefix_hash=prefix_digest if skip == "already_warm" else None,
            )
        slot = self._slots[model.id]
        payload = prepare_prefill_payload(model, request.payload)
        prefill_request = request.model_copy(update={"payload": payload})
        adapter = self.adapters.get(model.engine)

        slot.active_requests += 1
        slot.drain_event.clear()
        started = self.clock()
        released = False
        entry: _PrefillEntry | None = None

        def _cleanup() -> None:
            nonlocal released
            if released:
                return
            released = True
            slot.active_requests -= 1
            if slot.active_requests == 0:
                slot.drain_event.set()
            if entry is not None and self._prefill_tasks.get(model.id) is entry:
                self._prefill_tasks.pop(model.id, None)

        async def _run() -> InvokeResult:
            try:
                with self.activity.track(model, payload, streaming=False, record_generation=False) as row:
                    row["state"] = "running"
                    return await adapter.invoke(model, prefill_request)
            finally:
                _cleanup()

        task = asyncio.create_task(_run())
        entry = _PrefillEntry(task=task, source=source, cleanup=_cleanup)
        self._prefill_tasks[model.id] = entry
        task.add_done_callback(lambda _: _cleanup())
        try:
            result = await task
        except asyncio.CancelledError:
            current = asyncio.current_task()
            if current is not None and current.cancelling():
                if not task.done():
                    task.cancel()
                    with CancelScope(shield=True):
                        await asyncio.wait({task})
                _cleanup()
                raise
            _cleanup()
            return PrefillOutcome(
                status="preempted",
                reason=entry.preempt_reason or "interactive_request",
                model_id=model.id,
                prefix_hash=prefix_digest,
            )
        except AdapterBusyError:
            return PrefillOutcome(status="skipped", reason="slot_busy", model_id=model.id)
        except (AdapterOperationError, VolumeUnavailableError):
            if entry.preempt_reason is not None:
                return PrefillOutcome(
                    status="preempted",
                    reason=entry.preempt_reason,
                    model_id=model.id,
                    prefix_hash=prefix_digest,
                )
            raise
        except Exception as exc:
            if entry.preempt_reason is not None:
                return PrefillOutcome(
                    status="preempted",
                    reason=entry.preempt_reason,
                    model_id=model.id,
                    prefix_hash=prefix_digest,
                )
            raise AdapterOperationError(f"Failed to prefill {model.id}: {exc}") from exc
        finally:
            if task.done():
                _cleanup()

        self._record_prefill_warm(model.id, prefix_digest)
        duration_ms = round(max(0.0, (self.clock() - started) * 1000.0), 1)
        return PrefillOutcome(
            status="warmed",
            model_id=model.id,
            prefix_hash=prefix_digest,
            ttl_sec=ttl_sec,
            duration_ms=duration_ms,
            prompt_tokens=_extract_prompt_tokens(result.data),
        )

    def preferred_modality(self) -> Modality | None:
        ready = (slot for slot in self._slots.values() if slot.state == SlotState.READY)
        slot = max(ready, key=lambda slot: (slot.model.tier != MICRO, slot.last_used_at), default=None)
        return slot.model.modality if slot else None

    async def _evict(self, slot: LoadedSlot) -> None:
        slot.state = SlotState.DRAINING
        try:
            await self.cancel_prefill(slot.model.id, reason="slot_unloading")
            if slot.active_requests:
                await asyncio.wait_for(slot.drain_event.wait(), self.config.drain_timeout_sec)
        except TimeoutError as exc:
            slot.state = SlotState.READY
            raise DrainTimeoutError(f"Timed out draining {slot.model.id}") from exc
        except BaseException:
            slot.state = SlotState.READY
            raise
        slot.state = SlotState.UNLOADING
        await self._finish_transition(self._unload(slot))

    async def _unload(self, slot: LoadedSlot) -> None:
        model = slot.model
        try:
            await self.adapters.get(model.engine).stop(model)
        except BaseException as exc:
            slot.state = SlotState.READY
            if isinstance(exc, Exception):
                raise AdapterOperationError(f"Failed to stop {model.id}: {exc}") from exc
            raise
        del self._slots[model.id]
        self._readmit.discard(model.id)
        self._prefill_warm.pop(model.id, None)

    async def evict_model(self, model_id: str) -> bool:
        self.get_model(model_id)
        async with self._transition:
            slot = self._slots.get(model_id)
            if slot is None:
                return False
            await self._evict(slot)
            return True

    @asynccontextmanager
    async def engine_maintenance(self, engines: set[str]) -> AsyncIterator[None]:
        """Drain affected slots and prevent new leases for the duration of maintenance."""
        async with self._transition:
            if engines & self._maintenance_engines:
                raise ModelBusyError("Engine maintenance already in progress")
            self._maintenance_engines.update(engines)
            try:
                for slot in list(self._slots.values()):
                    if slot.model.engine in engines:
                        await self._evict(slot)
            except BaseException:
                self._maintenance_engines.difference_update(engines)
                raise
        try:
            yield
        finally:
            self._maintenance_engines.difference_update(engines)

    async def evict_all(self, include_micro: bool = False) -> list[str]:
        evicted = []
        async with self._transition:
            for slot in list(self._slots.values()):
                if include_micro or slot.model.tier != MICRO:
                    await self._evict(slot)
                    evicted.append(slot.model.id)
        return evicted

    async def reap_idle_once(self) -> list[str]:
        evicted = []
        async with self._transition:
            for slot in list(self._slots.values()):
                ttl = slot.model.idle_ttl_sec
                if self._slot_is_idle_or_prefill_only(slot) and ttl > 0 and self.clock() - slot.last_used_at >= ttl:
                    try:
                        await self._evict(slot)
                    except AdapterOperationError:
                        logger.exception("Idle eviction failed for %s", slot.model.id)
                    else:
                        evicted.append(slot.model.id)
        return evicted

    def idle_model_ids(self) -> list[str]:
        return [slot.model.id for slot in self._slots.values() if slot.state == SlotState.READY and not slot.active_requests]

    def loaded_model_ids(self) -> set[str]:
        return {
            model_id
            for model_id, slot in self._slots.items()
            if slot.state in {SlotState.LOADING, SlotState.READY}
        }

    def status(self) -> dict:
        return {
            "soft_budget_gb": self.config.soft_budget_gb,
            "hard_budget_gb": self.config.hard_budget_gb,
            "micro_budget_gb": self.config.micro_budget_gb,
            "allocated_gb": sum(slot.allocated_gb for slot in self._slots.values()),
            "loaded_slots": [slot.model_dump(mode="json") for slot in self._slots.values()],
        }

    def active_http_ports(self) -> set[int]:
        return {
            port for slot in self._slots.values()
            if (port := self.adapters.get(slot.model.engine).active_http_port(slot.model)) is not None
        }

    async def external_services(self, *, fresh=False) -> list[ExternalServiceStatus]:
        async with self._probe_lock:
            active = self.active_http_ports()
            if self._external_cache and not fresh:
                expires, previous, services = self._external_cache
                if previous == active and self.clock() < expires:
                    return services
            models = self.models.values()
            ports, _ = probe_targets(models)

            def scan():
                return process_snapshot(ports, managed.managed_groups())

            snapshot = await asyncio.to_thread(scan)
            observed = await probe_external_engines(managed_ports=active, snapshot=snapshot, models=models)
            current_ports = self.active_http_ports()
            services = [s for s in observed if s.listening and s.port not in current_ports]
            self.unmanaged_processes = snapshot.unmanaged
            self._external_cache = self.clock() + 2.5, active, services
            return services

    async def reclaim_external(self, allow_stop):
        async with self._transition:
            services = await self.external_services(fresh=True)
            _, keys = probe_targets(self.models.values())
            before = await asyncio.to_thread(self.memory_probe)
            try:
                actions = await reclaim_services(services, keys, allow_stop)
            finally:
                self._external_cache = None
            after = await asyncio.to_thread(self.memory_probe)
            return {"before": before, "after": after, "actions": actions}

    def start_reaper(self) -> None:
        if self._reaper is None:
            self._reaper = asyncio.create_task(self._reap_loop())

    async def _reap_loop(self) -> None:
        while True:
            await asyncio.sleep(self.config.reaper_interval_sec)
            await self.reap_idle_once()

    async def stop_reaper(self) -> None:
        if self._reaper is not None:
            self._reaper.cancel()
            try:
                await self._reaper
            except asyncio.CancelledError:
                pass
            finally:
                self._reaper = None
