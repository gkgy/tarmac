import asyncio

import pytest

from tarmac.core.scheduler import MemoryLeaseScheduler, ModelBusyError
from tarmac.models import InvokeRequest


@pytest.mark.parametrize("kind", ["ocr", "text"])
@pytest.mark.parametrize("foreground", ["warm-a", "warm-b"])
async def test_foreground_preempts_only_background_page(config, catalog, registry, guard, mock, memory, monkeypatch, foreground, kind):
    scheduler = MemoryLeaseScheduler(config.memory, catalog, registry, guard, lambda: memory)
    started = asyncio.Event()
    cancelled = asyncio.Event()
    original = mock.invoke

    async def invoke(model, request, **kwargs):
        if request.payload.get("page"):
            started.set()
            try:
                await asyncio.Future()
            finally:
                cancelled.set()
        return await original(model, request, **kwargs)

    monkeypatch.setattr(mock, "invoke", invoke)
    page = InvokeRequest(model_id="warm-a", payload={"page": True})
    background = asyncio.create_task(scheduler.run_background(kind, page, memory, 0, False))
    await asyncio.wait_for(started.wait(), 2)
    async with scheduler.lease(foreground):
        assert cancelled.is_set()
        with pytest.raises(ModelBusyError):
            await background
        with pytest.raises(ModelBusyError):
            await scheduler.run_background(kind, page, memory, 0, False)
    assert scheduler.background_reason(memory, 0, False) == "foreground_grace"


async def test_background_cannot_displace_resident_foreground(config, catalog, registry, guard, mock, memory):
    now = 0
    scheduler = MemoryLeaseScheduler(config.memory, catalog, registry, guard, lambda: memory, clock=lambda: now)
    async with scheduler.lease("exclusive"):
        pass
    now = 8
    assert scheduler.background_reason(memory, 0, False) == "foreground_grace"
    now = 90
    page = InvokeRequest(model_id="warm-a", payload={})
    with pytest.raises(ModelBusyError, match="foreground_resident"):
        await scheduler.run_background("text", page, memory, 0, False)
    assert mock.loaded == {"exclusive"}
    await scheduler.reap_idle_once()
    await scheduler.run_background("text", page, memory, 0, False)
    async with scheduler.lease("warm-b"):
        assert mock.loaded == {"warm-b"}


async def test_stale_background_probe_cannot_overtake_foreground(config, catalog, registry, guard, mock, memory):
    now = 0
    scheduler = MemoryLeaseScheduler(config.memory, catalog, registry, guard, lambda: memory, clock=lambda: now)
    epoch = scheduler.foreground_epoch
    async with scheduler.foreground("warm-b", "enqueue"):
        pass
    now = 90
    call = InvokeRequest(model_id="warm-a", payload={})
    with pytest.raises(ModelBusyError, match="foreground_arrival"):
        await scheduler.run_background("text", call, memory, 0, False, epoch=epoch)
    assert not mock.loaded


async def test_enqueuing_foreground_stops_page_before_claim(config, catalog, registry, guard, memory, mock):
    import httpx

    from tarmac.gateway.app import create_app

    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    mock.invoke_latency = 2
    transport = httpx.ASGITransport(app=app)
    async with app.router.lifespan_context(app), httpx.AsyncClient(transport=transport, base_url="http://localhost") as api:
        page = InvokeRequest(model_id="warm-a", payload={})
        task = asyncio.create_task(app.state.scheduler.run_background("text", page, memory, 0, False))
        async with asyncio.timeout(2):
            while not mock.invocation_log:
                await asyncio.sleep(.005)
        for model in ("warm-a", "warm-b"):
            response = await api.post("/api/jobs", json={"model_id": model, "payload": {}})
            assert response.status_code == 201
        with pytest.raises(ModelBusyError):
            await asyncio.wait_for(task, .3)
        assert await app.state.jobs.queued_count() == 2
