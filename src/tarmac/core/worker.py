import asyncio
import base64
import logging

import aiosqlite

from tarmac.core.activity import metadata
from tarmac.core.jobs import JobQueue
from tarmac.core.scheduler import MemoryLeaseScheduler, request_source
from tarmac.models import InvokeRequest, JobRecord

logger = logging.getLogger(__name__)


class JobWorker:
    def __init__(self, queue: JobQueue, scheduler: MemoryLeaseScheduler, *, poll_interval: float = 1):
        self.queue = queue
        self.scheduler = scheduler
        self.poll_interval = poll_interval
        self._wake = asyncio.Event()
        self._stopping = False
        self._loop_task: asyncio.Task | None = None
        self._job_task: asyncio.Task | None = None

    def start(self) -> None:
        if self._loop_task is None:
            self._stopping = False
            self._loop_task = asyncio.create_task(self._run(), name="tarmac-job-worker")

    def wake(self) -> None:
        self._wake.set()

    async def stop(self) -> None:
        self._stopping = True
        self.wake()
        if self._job_task is not None:
            self._job_task.cancel()
        if self._loop_task is not None:
            await self._loop_task
            self._loop_task = None

    async def _run(self) -> None:
        while not self._stopping:
            self._wake.clear()
            try:
                job = await self.queue.claim_next(self.scheduler.preferred_modality())
                if job is not None:
                    if self._stopping:
                        await self.queue.fail(job.id, "Worker stopped before inference")
                        return
                    self._job_task = asyncio.create_task(self._execute(job))
                    try:
                        await self._job_task
                    except asyncio.CancelledError:
                        if not self._stopping:
                            raise
                        await self.queue.fail(job.id, "Inference interrupted by worker shutdown")
                    finally:
                        self._job_task = None
                    continue
            except aiosqlite.Error:
                logger.exception("Job worker SQLite operation failed")
            if not self._stopping:
                try:
                    await asyncio.wait_for(self._wake.wait(), self.poll_interval)
                except TimeoutError:
                    continue

    async def _execute(self, job: JobRecord) -> None:
        metadata.set({**job.activity, "job_id": job.id, "priority": job.priority})
        request_source.set(job.activity.get("source", "unknown"))
        async def update(progress: float | None, phase: str | None) -> None:
            await self.queue.update_progress(job.id, progress, phase)

        try:
            result = await self.scheduler.invoke(
                InvokeRequest(model_id=job.model_id, payload=job.payload), progress=update,
            )
            data = dict(result.data)
            if isinstance(data.get("audio"), bytes):
                audio = data.pop("audio")
                if not data.get("path"):
                    data["audio_base64"] = base64.b64encode(audio).decode("ascii")
            await self.queue.complete(job.id, data)
        except Exception as exc:  # noqa: BLE001 - persist failures at the background job boundary.
            await self.queue.fail(job.id, str(exc))
