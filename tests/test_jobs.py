import asyncio

from tarmac.core.jobs import JobQueue
from tarmac.models import JobStatus, Modality


async def test_crud_and_persistence(tmp_path):
    queue = JobQueue(tmp_path / "test.db")
    await queue.init()
    done = await queue.submit("a", Modality.LLM, {"message": "你好"})
    failed = await queue.submit("b", Modality.IMAGE, {})
    cancelled = await queue.submit("c", Modality.VIDEO, {})
    assert await queue.queued_count() == 3
    assert (await queue.cancel(cancelled.id)).status == JobStatus.CANCELLED
    assert await queue.complete(done.id, {}) is None
    assert (await queue.claim_next()).id == done.id
    assert (await queue.complete(done.id, {"text": "hi"})).result == {"text": "hi"}
    assert (await queue.claim_next()).id == failed.id
    assert (await queue.fail(failed.id, "error")).error == "error"
    assert await queue.claim_next() is None
    assert await queue.get("missing") is None
    reopened = JobQueue(queue.path)
    await reopened.init()
    assert (await reopened.get(done.id)).payload == {"message": "你好"}
    assert [job.id for job in await reopened.list_jobs(JobStatus.FAILED)] == [failed.id]
    assert len(await reopened.list_jobs(limit=1)) == 1


async def test_priority_affinity_fifo_and_concurrent_claim(tmp_path):
    queue = JobQueue(tmp_path / "test.db")
    await queue.init()
    oldest = await queue.submit("a", Modality.LLM, {})
    video1 = await queue.submit("b", Modality.VIDEO, {})
    video2 = await queue.submit("b", Modality.VIDEO, {})
    high = await queue.submit("a", Modality.LLM, {}, priority=10)
    assert (await queue.claim_next(Modality.VIDEO)).id == high.id
    assert (await queue.claim_next(Modality.VIDEO)).id == video1.id
    assert (await queue.claim_next(Modality.VIDEO)).id == video2.id
    claimed = await asyncio.gather(queue.claim_next(), queue.claim_next())
    assert [job.id for job in claimed if job is not None] == [oldest.id]


async def test_additive_progress_migration(tmp_path):
    import sqlite3
    from contextlib import closing

    path = tmp_path / "legacy.db"
    with closing(sqlite3.connect(path)) as connection, connection:
        connection.executescript("""
            CREATE TABLE jobs (
                sequence INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, model_id TEXT NOT NULL,
                modality TEXT NOT NULL, payload TEXT NOT NULL, priority INTEGER NOT NULL,
                status TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
                result TEXT, error TEXT
            );
            INSERT INTO jobs VALUES (
                1, 'old', 'video', 'video', '{}', 0, 'queued', '2026-07-01T00:00:00Z',
                '2026-07-01T00:00:00Z', NULL, NULL
            );
        """)
    queue = JobQueue(path)
    await asyncio.gather(queue.init(), JobQueue(path).init())
    queued = await queue.get("old")
    assert queued.progress is queued.phase is None
    assert await queue.update_progress(queued.id, 0.1, "loading") is None
    assert (await queue.claim_next()).id == "old"
    assert (await queue.update_progress("old", 0.4, "denoising")).progress == 0.4
    assert (await queue.update_progress("old", None, "decoding")).progress == 0.4
    assert (await queue.get("old")).phase == "decoding"
    completed = await queue.complete("old", {"path": "/tmp/clip.mp4"})
    assert completed.phase == "completed" and completed.progress == 1
    assert await queue.update_progress("old", 0.5, "stale") is None


async def test_worker_runs_affinity_then_fifo(config, catalog, registry, guard, memory, mock):
    from tarmac.core.scheduler import MemoryLeaseScheduler
    from tarmac.core.worker import JobWorker

    queue = JobQueue(config.database.path)
    await queue.init()
    scheduler = MemoryLeaseScheduler(config.memory, catalog, registry, guard, lambda: memory)
    async with scheduler.lease("warm-a"):
        pass
    async with scheduler.lease("micro"):
        pass
    oldest = await queue.submit("video", Modality.VIDEO, {"prompt": "test"})
    preferred = await queue.submit("warm-a", Modality.LLM, {"messages": []})
    worker = JobWorker(queue, scheduler)
    try:
        worker.start()
        async with asyncio.timeout(2):
            while (await queue.get(oldest.id)).status != JobStatus.COMPLETED:
                await asyncio.sleep(0.01)
        assert [request.model_id for request in mock.invocation_log] == ["warm-a", "video"]
        assert (await queue.get(preferred.id)).result == {"text": "Mock response from warm-a"}
    finally:
        await worker.stop()
        await scheduler.evict_all(include_micro=True)


async def test_worker_failure_and_shutdown(config, catalog, registry, guard, memory, mock):
    from tarmac.core.scheduler import MemoryLeaseScheduler
    from tarmac.core.worker import JobWorker

    queue = JobQueue(config.database.path)
    await queue.init()
    scheduler = MemoryLeaseScheduler(config.memory, catalog, registry, guard, lambda: memory)
    worker = JobWorker(queue, scheduler, poll_interval=30)
    mock.failure_mode = "invoke"
    try:
        worker.start()
        failed = await queue.submit("video", Modality.VIDEO, {})
        worker.wake()
        async with asyncio.timeout(2):
            while (await queue.get(failed.id)).status != JobStatus.FAILED:
                await asyncio.sleep(0.01)
        assert "Mock invoke failed" in (await queue.get(failed.id)).error
        mock.failure_mode = None
        mock.invoke_latency = 30
        interrupted = await queue.submit("video", Modality.VIDEO, {})
        worker.wake()
        async with asyncio.timeout(2):
            while (await queue.get(interrupted.id)).progress is None:
                await asyncio.sleep(0.01)
        assert (await queue.get(interrupted.id)).phase == "mock inference"
    finally:
        await worker.stop()
        await scheduler.evict_all(include_micro=True)
    assert (await queue.get(interrupted.id)).status == JobStatus.FAILED
    assert scheduler.status()["loaded_slots"] == []


async def test_concurrent_initialization_of_new_database(tmp_path):
    for index in range(5):
        path = tmp_path / f"new-{index}.db"
        queues = [JobQueue(path) for _ in range(4)]
        await asyncio.gather(*(queue.init() for queue in queues))
        job = await queues[0].submit("a", Modality.LLM, {})
        assert (await queues[-1].get(job.id)).status == JobStatus.QUEUED
