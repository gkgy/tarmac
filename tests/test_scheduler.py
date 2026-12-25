import asyncio
from unittest.mock import AsyncMock

import pytest

from tarmac.core.scheduler import (
    AdapterOperationError,
    DrainTimeoutError,
    MemoryBudgetError,
    MemoryLeaseScheduler,
    ModelBusyError,
)
from tarmac.core.volume import VolumeUnavailableError


@pytest.fixture
def scheduler(config, catalog, registry, guard, memory, monkeypatch):
    scheduler = MemoryLeaseScheduler(config.memory, catalog, registry, guard, lambda: memory)
    monkeypatch.setattr(scheduler, "external_services", AsyncMock(return_value=[]))
    return scheduler


async def load(scheduler, *model_ids):
    for model_id in model_ids:
        async with scheduler.lease(model_id):
            pass


def slots(scheduler):
    return {slot["model"]["id"]: slot for slot in scheduler.status()["loaded_slots"]}


async def test_micro_coexists_with_exclusive(scheduler):
    await load(scheduler, "micro", "exclusive", "micro-2")
    assert set(slots(scheduler)) == {"micro", "micro-2", "exclusive"}
    scheduler.config.micro_budget_gb = 3
    await scheduler.evict_model("micro-2")
    with pytest.raises(MemoryBudgetError):
        await load(scheduler, "micro-2")


async def test_warm_evicts_lru_and_preserves_micro(scheduler):
    await load(scheduler, "micro", "warm-a", "warm-b", "warm-a", "warm-c")
    assert set(slots(scheduler)) == {"micro", "warm-a", "warm-c"}


async def test_soft_budget_does_not_evict_micro(scheduler):
    await load(scheduler, "micro")
    scheduler.config.soft_budget_gb = 21
    with pytest.raises(MemoryBudgetError):
        await load(scheduler, "warm-a")
    assert set(slots(scheduler)) == {"micro"}


async def test_exclusive_preempts_all_warm_and_warm_can_preempt_exclusive(scheduler, mock):
    await load(scheduler, "micro", "warm-a", "warm-b", "exclusive")
    assert set(slots(scheduler)) == {"micro", "exclusive"}
    assert mock.lifecycle_log[-3:] == [
        ("stop", "warm-a"), ("stop", "warm-b"), ("start", "exclusive"),
    ]
    await load(scheduler, "warm-a")
    assert set(slots(scheduler)) == {"micro", "warm-a"}


async def test_drain_waits_and_blocks_new_leases(scheduler, mock):
    scheduler.config.drain_timeout_sec = 2
    lease = await scheduler.acquire("warm-a")
    async with asyncio.TaskGroup() as group:
        pending = group.create_task(load(scheduler, "exclusive"))
        async with asyncio.timeout(1):
            while slots(scheduler)["warm-a"]["state"] != "draining":
                await asyncio.sleep(0.001)
        continuation = group.create_task(load(scheduler, "warm-a"))
        await asyncio.sleep(.01)
        assert not continuation.done()
        assert not pending.done()
        assert await mock.health(scheduler.get_model("warm-a"))
        await scheduler.release(lease)
        await scheduler.release(lease)
    assert mock.lifecycle_log[-3:] == [("start", "exclusive"), ("stop", "exclusive"), ("start", "warm-a")]


async def test_tool_continuation_waits_through_unloading(scheduler, mock):
    await load(scheduler, "warm-a")
    mock.stop_latency = .05
    switch = asyncio.create_task(load(scheduler, "exclusive"))
    async with asyncio.timeout(1):
        while slots(scheduler)["warm-a"]["state"] != "unloading":
            await asyncio.sleep(.001)
    await asyncio.gather(switch, load(scheduler, "warm-a"))
    assert set(slots(scheduler)) == {"warm-a"}


async def test_drain_timeout_restores_slot(scheduler, mock):
    async with scheduler.lease("warm-a"):
        with pytest.raises(DrainTimeoutError):
            await scheduler.evict_model("warm-a")
        assert slots(scheduler)["warm-a"]["state"] == "ready"
        assert await mock.health(scheduler.get_model("warm-a"))


async def test_idle_ttl_counts_from_last_release(scheduler):
    now = 0
    scheduler.clock = lambda: now
    await load(scheduler, "micro")
    async with scheduler.lease("warm-a"):
        now = 50
        assert await scheduler.reap_idle_once() == []
    now = 59
    assert await scheduler.reap_idle_once() == []
    now = 60
    assert await scheduler.reap_idle_once() == ["warm-a"]
    assert set(slots(scheduler)) == {"micro"}


async def test_unmounted_rejection_and_evict_all(scheduler, guard):
    await load(scheduler, "micro", "warm-a")
    guard.mounted = False
    with pytest.raises(VolumeUnavailableError):
        await scheduler.acquire("warm-a")
    with pytest.raises(VolumeUnavailableError):
        await scheduler.acquire("exclusive")
    assert await scheduler.evict_all() == ["warm-a"]
    assert await scheduler.evict_all(include_micro=True) == ["micro"]
    assert slots(scheduler) == {}


async def test_live_pressure_only_blocks_new_non_micro_loads(scheduler, memory):
    await load(scheduler, "warm-a")
    memory.pressure_level = "critical"
    memory.available_gb = 1
    await load(scheduler, "warm-a", "micro")
    with pytest.raises(MemoryBudgetError):
        await load(scheduler, "warm-b")


async def test_l001_admits_h3_image_under_normal_kernel_pressure(scheduler, memory):
    model = scheduler.get_model("minimax-h3-image")
    memory.available_gb = 24.5
    memory.used_gb = 39.5
    memory.wired_gb = 6
    assert memory.total_gb == 64 and memory.pressure_level == "normal"
    await load(scheduler, model.id)
    assert slots(scheduler)[model.id]["allocated_gb"] == 28


@pytest.mark.parametrize("wired, swap", [(31, 0), (6, 32)])
async def test_live_wired_and_swap_limits(scheduler, memory, wired, swap):
    memory.wired_gb = wired
    memory.swap_used_gb = swap
    with pytest.raises(MemoryBudgetError, match="wired=.*swap="):
        await load(scheduler, "minimax-h3-image")
    await load(scheduler, "micro")


async def test_concurrent_loading_starts_once_and_failure_recovers(scheduler, mock):
    mock.failure_mode = "start"
    with pytest.raises(AdapterOperationError):
        await load(scheduler, "warm-a")
    assert slots(scheduler) == {}
    mock.failure_mode = None
    mock.start_latency = 0.01
    leases = await asyncio.gather(scheduler.acquire("warm-a"), scheduler.acquire("warm-a"))
    assert slots(scheduler)["warm-a"]["active_requests"] == 2
    assert mock.lifecycle_log == [("start", "warm-a")]
    for lease in leases:
        await scheduler.release(lease)
    mock.failure_mode = "stop"
    with pytest.raises(AdapterOperationError):
        await scheduler.evict_model("warm-a")
    assert slots(scheduler)["warm-a"]["state"] == "ready"


async def test_cancelling_during_start_leaves_no_leaked_lease(scheduler, mock):
    mock.start_latency = 0.04
    task = asyncio.create_task(scheduler.acquire("warm-a"))
    async with asyncio.timeout(1):
        while "warm-a" not in slots(scheduler):
            await asyncio.sleep(0.001)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    assert slots(scheduler)["warm-a"]["active_requests"] == 0
    assert await scheduler.evict_model("warm-a")


async def test_external_q8_must_yield_before_warm_start(scheduler, monkeypatch, mock):
    from tarmac.models import ExternalServiceStatus

    splash = scheduler.get_model("exclusive").model_copy(update={
        "id": "q8", "engine": "splash", "engine_config": {"coordinate_idle_weights": True},
    })
    scheduler.models["q8"] = splash
    service = ExternalServiceStatus("Splash", 8000, listening=True, pid=91, residency="loaded",
                                    loaded_models=["q8"], footprint_gb=32)
    scheduler.external_services.return_value = [service]
    reclaim = AsyncMock(return_value=[{"status": "refused", "http_status": 409}])
    monkeypatch.setattr("tarmac.core.scheduler.reclaim_services", reclaim)
    with pytest.raises(ModelBusyError):
        await load(scheduler, "warm-a")
    assert mock.lifecycle_log == []
    reclaim.return_value = [{"status": "requested", "http_status": 200}]
    await load(scheduler, "warm-a")
    assert reclaim.await_count == 2
    assert reclaim.call_args.args[2] is False


async def test_unavailable_attached_splash_preserves_ready_foreground(scheduler, mock):
    scheduler.models["q8"] = scheduler.get_model("exclusive").model_copy(update={
        "id": "q8", "engine": "splash", "engine_config": {"coordinate_idle_weights": True},
    })
    scheduler.adapters.register(type(mock)(name="splash"))
    await load(scheduler, "exclusive")
    with pytest.raises(AdapterOperationError, match="attached Splash unavailable"):
        await load(scheduler, "q8")
    assert mock.lifecycle_log == [("start", "exclusive")]


async def test_upstream_507_invalidates_ready_slot_for_readmission(scheduler, mock, monkeypatch):
    from tarmac.models import InvokeRequest

    call = InvokeRequest(model_id="warm-a", payload={})
    invoke = AsyncMock(side_effect=AdapterOperationError("mock chat returned HTTP 507", upstream_status=507))
    monkeypatch.setattr(mock, "invoke", invoke)
    with pytest.raises(AdapterOperationError):
        await scheduler.invoke(call)
    await load(scheduler, "warm-a")
    assert mock.lifecycle_log == [("start", "warm-a"), ("stop", "warm-a"), ("start", "warm-a")]


async def test_memory_history_reclaims_only_when_needed(scheduler, memory):
    scheduler.incidents = None
    await load(scheduler, "warm-b")
    from tarmac.core.incidents import IncidentJournal
    journal = IncidentJournal(scheduler.get_model("warm-a").path.parent / "history.db", lambda: memory)
    scheduler.incidents = journal
    target = scheduler.get_model("warm-a")
    await journal.record(target, "stream_open", AdapterOperationError("memory", upstream_status=507))
    memory.available_gb = 8
    await load(scheduler, target.id)
    assert set(slots(scheduler)) == {target.id}
    history = await journal.history(10)
    assert history["actions"][0]["action"] == "evict_for_memory_history"
