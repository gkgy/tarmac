"""Local inference diagnostics. Store structured metadata, never request bodies."""
import asyncio
import logging
import re
from contextlib import asynccontextmanager
from datetime import UTC, datetime, timedelta

import aiosqlite

logger = logging.getLogger(__name__)

SCHEMA = """
CREATE TABLE IF NOT EXISTS inference_incidents (
    id INTEGER PRIMARY KEY, occurred TEXT NOT NULL, model TEXT NOT NULL,
    engine TEXT NOT NULL, phase TEXT NOT NULL, reason TEXT NOT NULL,
    upstream_status INTEGER, available_gb REAL, swap_gb REAL, pressure TEXT
);
"""


def incident_bursts(recent):
    """Group newest-first rows into anchored 60-second windows, retaining raw rows."""
    current = {}
    bursts = []
    for row in recent:
        key = (row["model"], row["phase"], row["reason"], row.get("upstream_status"))
        stamp = datetime.fromisoformat(row["occurred"])
        if key not in current or (current[key][0] - stamp).total_seconds() > 60:
            burst = []
            bursts.append(burst)
            current[key] = stamp, burst
        current[key][1].append(row)
    return bursts


class IncidentJournal:
    def __init__(self, path, memory_probe):
        self.path = path
        self.memory_probe = memory_probe

    @asynccontextmanager
    async def connection(self):
        async with aiosqlite.connect(self.path) as db:
            await db.execute(SCHEMA)
            await db.execute("""CREATE INDEX IF NOT EXISTS incident_memory_history
                                ON inference_incidents(model, upstream_status, occurred)""")
            await db.execute("""CREATE TABLE IF NOT EXISTS inference_actions (
                id INTEGER PRIMARY KEY, occurred TEXT NOT NULL, model TEXT NOT NULL,
                previous_model TEXT NOT NULL, action TEXT NOT NULL)""")
            yield db

    @asynccontextmanager
    async def observe(self, model, phase):
        try:
            yield
        except Exception as error:
            try:
                await self.record(model, phase, error)
            except Exception:
                logger.exception("Unable to persist inference incident")
            raise

    async def record(self, model, phase, error):
        try:
            memory = await asyncio.to_thread(self.memory_probe)
        except (OSError, ValueError, RuntimeError):
            memory = None
        code = getattr(error, "upstream_status", None)
        reason = type(error).__name__
        if reason == "AdapterOperationError" and (match := re.search(r"process exited (-?\d+)", str(error))):
            reason = "EngineProcessExit(" + match[1] + ")"
        if code == 507:
            reason = "UpstreamInsufficientMemory"
        async with self.connection() as db:
            await db.execute("""
                INSERT INTO inference_incidents
                (occurred,model,engine,phase,reason,upstream_status,available_gb,swap_gb,pressure)
                VALUES (?,?,?,?,?,?,?,?,?)
            """, (datetime.now(UTC).isoformat(), model.id, model.engine, phase, reason, code,
                  memory.available_gb if memory else None, memory.swap_used_gb if memory else None,
                  memory.pressure_level if memory else None))
            await db.commit()

    async def action(self, model, previous, action):
        try:
            async with self.connection() as db:
                await db.execute("""
                    INSERT INTO inference_actions(occurred,model,previous_model,action) VALUES (?,?,?,?)
                """, (datetime.now(UTC).isoformat(), model.id, previous.id, action))
                await db.commit()
        except (OSError, aiosqlite.Error):
            logger.exception("Unable to persist scheduling action")

    async def had_memory_failure(self, model_id):
        since = (datetime.now(UTC) - timedelta(days=7)).isoformat()
        try:
            async with (
                self.connection() as db,
                db.execute("""
                    SELECT 1 FROM inference_incidents WHERE model=? AND upstream_status=507 AND occurred>=? LIMIT 1
                """, (model_id, since)) as cur,
            ):
                return await cur.fetchone() is not None
        except (OSError, aiosqlite.Error):
            logger.exception("Unable to read memory history for %s", model_id)
            return False

    async def history(self, limit):
        async with self.connection() as db:
            db.row_factory = aiosqlite.Row
            async with db.execute("SELECT * FROM inference_incidents ORDER BY occurred DESC, id DESC LIMIT ?", (limit,)) as cur:
                recent = [dict(row) for row in await cur.fetchall()]
            async with db.execute("""
                SELECT model, engine, phase, reason, upstream_status, COUNT(*) AS occurrences, MAX(id) AS latest
                FROM inference_incidents GROUP BY model,engine,phase,reason,upstream_status
                ORDER BY occurrences DESC, latest DESC LIMIT ?
            """, (limit,)) as cur:
                groups = [dict(row) for row in await cur.fetchall()]
            async with db.execute("SELECT * FROM inference_actions ORDER BY id DESC LIMIT ?", (limit,)) as cur:
                actions = [dict(row) for row in await cur.fetchall()]
        return {"recent": recent, "bursts": incident_bursts(recent), "groups": groups, "actions": actions}
