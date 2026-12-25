import asyncio
import json
import os
import sqlite3
from datetime import UTC, datetime
from pathlib import Path
from uuid import uuid4

import aiosqlite

from tarmac.core.activity import OPERATIONS, describe
from tarmac.core.launcher import _process_identity
from tarmac.models import JobRecord, JobStatus, Modality


class JobQueue:
    def __init__(self, path: str | Path):
        self.path = Path(path)
        self._claim_owner = None

    async def init(self) -> None:
        self.path.parent.mkdir(parents=True, exist_ok=True)
        async with aiosqlite.connect(self.path) as db:
            # SQLite may return BUSY immediately while another connection switches journal mode.
            for attempt in range(6):
                try:
                    async with db.execute("PRAGMA journal_mode=WAL") as cursor:
                        await cursor.fetchone()
                    break
                except sqlite3.OperationalError as exc:
                    if exc.sqlite_errorcode not in {sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED} or attempt == 5:
                        raise
                    await asyncio.sleep(0.05 * 2**attempt)
            await db.executescript("""
                BEGIN IMMEDIATE;
                CREATE TABLE IF NOT EXISTS jobs (
                    sequence INTEGER PRIMARY KEY,
                    id TEXT NOT NULL UNIQUE,
                    model_id TEXT NOT NULL,
                    modality TEXT NOT NULL,
                    payload TEXT NOT NULL,
                    priority INTEGER NOT NULL,
                    status TEXT NOT NULL,
                    created_at TEXT NOT NULL,
                    updated_at TEXT NOT NULL,
                    result TEXT,
                    error TEXT,
                    progress REAL,
                    phase TEXT
                );
                CREATE INDEX IF NOT EXISTS jobs_by_status_priority
                ON jobs (status, priority DESC, sequence);
            """)
            # The transaction serializes the read/ALTER sequence across gateway processes.
            async with db.execute("PRAGMA table_info(jobs)") as cursor:
                columns = {row[1] for row in await cursor.fetchall()}
            if "activity" not in columns:
                await db.execute("ALTER TABLE jobs ADD COLUMN activity TEXT")
            if "progress" not in columns:
                await db.execute("ALTER TABLE jobs ADD COLUMN progress REAL")
            if "phase" not in columns:
                await db.execute("ALTER TABLE jobs ADD COLUMN phase TEXT")
            if "claim_owner" not in columns:
                await db.execute("ALTER TABLE jobs ADD COLUMN claim_owner TEXT")
            async with db.execute("SELECT DISTINCT claim_owner FROM jobs WHERE status='running'") as cursor:
                owners = await cursor.fetchall()
            for (owner,) in owners:
                if owner:
                    pid, _, started = owner.partition("/")
                    identity = await asyncio.to_thread(_process_identity, int(pid))
                    if identity and identity[1] == started:
                        continue
                await db.execute("""
                    UPDATE jobs SET status='failed', phase='failed', error='daemon restarted while running',
                                    updated_at=? WHERE status='running' AND claim_owner IS ?
                """, (datetime.now(UTC).isoformat(), owner))
            await db.commit()

    @staticmethod
    def _record(row: aiosqlite.Row | None) -> JobRecord | None:
        if row is None:
            return None
        values = dict(row)
        values["activity"] = json.loads(values.get("activity") or "{}")
        values["payload"] = json.loads(values["payload"])
        if values["result"] is not None:
            values["result"] = json.loads(values["result"])
        return JobRecord.model_validate(values)

    async def _write(self, sql: str, parameters: tuple) -> JobRecord | None:
        async with aiosqlite.connect(self.path) as db:
            db.row_factory = aiosqlite.Row
            async with db.execute(sql, parameters) as cursor:
                record = self._record(await cursor.fetchone())
            await db.commit()
        return record

    async def submit(self, model_id: str, modality: Modality, payload: dict, priority: int = 0) -> JobRecord:
        now = datetime.now(UTC).isoformat()
        return await self._write("""
            INSERT INTO jobs (id, model_id, modality, payload, priority, status, created_at, updated_at, activity)
            VALUES (?, ?, ?, ?, ?, 'queued', ?, ?, ?) RETURNING *
        """, (str(uuid4()), model_id, modality, json.dumps(payload), priority, now, now,
              json.dumps(describe(modality, payload))))

    async def get(self, job_id: str) -> JobRecord | None:
        async with aiosqlite.connect(self.path) as db:
            db.row_factory = aiosqlite.Row
            async with db.execute("SELECT * FROM jobs WHERE id = ?", (job_id,)) as cursor:
                return self._record(await cursor.fetchone())

    async def list_jobs(self, status: JobStatus | None = None, limit: int = 50) -> list[JobRecord]:
        if limit < 1:
            raise ValueError("Limit must be positive")
        async with aiosqlite.connect(self.path) as db:
            db.row_factory = aiosqlite.Row
            async with db.execute("""
                SELECT * FROM jobs WHERE (? IS NULL OR status = ?)
                ORDER BY sequence DESC LIMIT ?
            """, (status, status, limit)) as cursor:
                return [self._record(row) for row in await cursor.fetchall()]

    async def waiting_activity(self):
        async with (
            aiosqlite.connect(self.path) as db,
            db.execute("""
                SELECT id, model_id, modality, created_at, priority, activity FROM jobs
                WHERE status = 'queued' ORDER BY priority DESC, sequence
            """) as cursor,
        ):
            return [{"source": "unknown", "title": "", "workspace": "", "session": "",
                         "operation": OPERATIONS.get(modality, "模型推理"), **json.loads(meta or "{}"),
                         "id": key, "model_id": model, "model_name": model, "state": "queued",
                         "started_at": created, "priority": priority}
                        for key, model, modality, created, priority, meta in await cursor.fetchall()]

    async def queued_count(self) -> int:
        async with (
            aiosqlite.connect(self.path) as db,
            db.execute("SELECT count(*) FROM jobs WHERE status = 'queued'") as cursor,
        ):
            return (await cursor.fetchone())[0]

    async def has_outstanding(self, model_id: str | None = None) -> bool:
        sql = (
            "SELECT 1 FROM jobs WHERE status IN ('queued', 'running') AND model_id = ? LIMIT 1"
            if model_id is not None
            else "SELECT 1 FROM jobs WHERE status IN ('queued', 'running') LIMIT 1"
        )
        params = (model_id,) if model_id is not None else ()
        async with (
            aiosqlite.connect(self.path) as db,
            db.execute(sql, params) as cursor,
        ):
            return await cursor.fetchone() is not None

    async def claim_next(self, preferred_modality: Modality | None = None) -> JobRecord | None:
        # Single UPDATE atomically selects and claims. Priority wins globally;
        # affinity breaks priority ties, then submission order breaks remaining ties.
        if self._claim_owner is None:
            identity = await asyncio.to_thread(_process_identity, os.getpid())
            if identity is None:
                raise RuntimeError("Cannot establish local job worker identity")
            self._claim_owner = f"{os.getpid()}/{identity[1]}"
        return await self._write("""
            UPDATE jobs SET claim_owner = ?, status = 'running', phase = 'starting', updated_at = ?
            WHERE sequence = (
                SELECT sequence FROM jobs WHERE status = 'queued'
                ORDER BY priority DESC, CASE WHEN modality = ? THEN 0 ELSE 1 END, sequence LIMIT 1
            ) RETURNING *
        """, (self._claim_owner, datetime.now(UTC).isoformat(), preferred_modality))

    async def update_progress(
        self, job_id: str, progress: float | None, phase: str | None,
    ) -> JobRecord | None:
        if progress is not None and not 0 <= progress <= 1:
            raise ValueError("Job progress must be between 0 and 1")
        return await self._write("""
            UPDATE jobs SET progress = COALESCE(?, progress), phase = COALESCE(?, phase), updated_at = ?
            WHERE id = ? AND status = 'running' RETURNING *
        """, (progress, phase, datetime.now(UTC).isoformat(), job_id))

    async def complete(self, job_id: str, result: dict) -> JobRecord | None:
        return await self._write("""
            UPDATE jobs SET status = 'completed', progress = 1, phase = 'completed', result = ?, updated_at = ?
            WHERE id = ? AND status = 'running' RETURNING *
        """, (json.dumps(result), datetime.now(UTC).isoformat(), job_id))

    async def fail(self, job_id: str, error: str) -> JobRecord | None:
        return await self._write("""
            UPDATE jobs SET status = 'failed', phase = 'failed', error = ?, updated_at = ?
            WHERE id = ? AND status = 'running' RETURNING *
        """, (error, datetime.now(UTC).isoformat(), job_id))

    async def cancel(self, job_id: str) -> JobRecord | None:
        return await self._write("""
            UPDATE jobs SET status = 'cancelled', updated_at = ?
            WHERE id = ? AND status = 'queued' RETURNING *
        """, (datetime.now(UTC).isoformat(), job_id))
