"""Per-user ownership records shared by direct clients and daemons."""

import asyncio
import fcntl
import hashlib
import json
import logging
import os
import signal
import subprocess
import tempfile
from contextlib import contextmanager
from functools import cache
from pathlib import Path

from tarmac.core.launcher import _process_identity

logger = logging.getLogger(__name__)


def runtime_directory() -> Path:
    return Path(os.environ.get("TARMAC_RUNTIME_DIR", Path.home() / "Library/Application Support/Tarmac/runtime"))


@contextmanager
def _records():
    directory = runtime_directory()
    directory.mkdir(mode=0o700, exist_ok=True, parents=True)
    with (directory / "managed-slots.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        path = directory / "managed-slots.json"
        entries = json.loads(path.read_text()) if path.exists() else []
        original = entries.copy()
        yield entries
        if entries != original:
            with tempfile.NamedTemporaryFile("w", dir=directory, delete=False) as output:
                json.dump(entries, output)
                output.flush()
                os.fsync(output.fileno())
            os.replace(output.name, path)


def _identity(pid):
    value = _process_identity(pid)
    if value is None:
        return None
    command, started = value
    # Compare the entire command without persisting user prompts or credentials.
    return hashlib.sha256(command.encode()).hexdigest(), started


@cache
def _owner_start(pid):
    return _process_identity(pid)[1]


def register(pid, model_id):
    with _records() as records:
        identity = _identity(pid)
        if identity is None:  # Short-lived helper already exited.
            return None
        try:
            group = os.getpgid(pid)
        except ProcessLookupError:
            return None
        if group != pid:
            raise RuntimeError(f"Managed child {pid} has no dedicated process group")
        command, started = identity
        record = {"pid": pid, "pgid": pid, "owner_pid": os.getpid(), "model_id": model_id,
                  "command": command, "lstart": started, "owner_lstart": _owner_start(os.getpid())}
        records[:] = [item for item in records if item["pid"] != pid]
        records.append(record)
        return record


def forget(record):
    if record:
        with _records() as records:
            if record in records:
                records.remove(record)


def _matches(record):
    pid = record["pid"]
    if type(pid) is not int or pid <= 1 or record["pgid"] != pid:
        return False
    try:
        return os.getpgid(pid) == pid and _identity(pid) == (record["command"], record["lstart"])
    except ProcessLookupError:
        return False


def managed_groups():
    if not (runtime_directory() / "managed-slots.json").exists():
        return set()
    with _records() as records:
        return {r["pgid"] for r in records if _matches(r)}


def _group_exists(group):
    try:
        os.killpg(group, 0)
        return True
    except ProcessLookupError:
        return False
    except PermissionError:
        # Darwin can return EPERM for a group consisting only of exiting children.
        rows = subprocess.check_output(["/bin/ps", "-axo", "pgid=,stat="], text=True)
        return any(fields[0] == str(group) and not fields[1].startswith("Z")
                   for line in rows.splitlines() if len(fields := line.split()) == 2)


async def stop_group(group):
    if group <= 1 or group == os.getpgrp():
        raise RuntimeError(f"Refusing to signal shared process group {group}")
    try:
        os.killpg(group, signal.SIGTERM)
        async with asyncio.timeout(5):
            while _group_exists(group):
                await asyncio.sleep(0.05)
    except TimeoutError:
        try:
            os.killpg(group, signal.SIGKILL)
        except ProcessLookupError:
            return
    except ProcessLookupError:
        return


async def sweep_orphans():
    if not (runtime_directory() / "managed-slots.json").exists():
        return
    directory = runtime_directory()
    with (directory / "sweep.lock").open("a") as sweep_lock:
        try:
            fcntl.flock(sweep_lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return  # Another gateway is already verifying and reaping.
        await _sweep_records()


async def _sweep_records():
    with _records() as records:
        candidates = records.copy()
    for record in candidates:
        # Never reap another running direct client or worktree.
        owner = _process_identity(record["owner_pid"])
        if owner and owner[1] == record.get("owner_lstart", owner[1]):
            continue
        if _matches(record):
            logger.warning("Reaping orphan model %s, PGID %d", record["model_id"], record["pgid"])
            await stop_group(record["pgid"])
        forget(record)
