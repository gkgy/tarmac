"""Offline dashboard and a compact, credential-free event stream."""

import asyncio
import base64
import hashlib
import json
import re
import stat
from collections.abc import AsyncIterator, Awaitable, Callable
from os import stat_result
from pathlib import Path

from fastapi import FastAPI, HTTPException, Request
from fastapi.encoders import jsonable_encoder
from fastapi.responses import FileResponse, HTMLResponse, StreamingResponse
from pydantic import BaseModel

from tarmac.config import StorageConfig
from tarmac.core.jobs import JobQueue
from tarmac.core.volume import VolumeGuard
from tarmac.models import JobRecord, JobStatus

PAGE = Path(__file__).with_name("static") / "dashboard.html"
_PAGE_HTML = PAGE.read_text(encoding="utf-8")


def memory_breakdown(memory, scheduler_state, services, processes):
    used = max(0, min(memory.used_gb, memory.total_gb))
    external = sum(s.footprint_gb or 0 for s in services if s.residency != "port_conflict")
    external += sum(p.footprint_gb or 0 for p in processes)
    external = min(used, external)
    slots = min(max(0, used - external), scheduler_state["allocated_gb"])
    return {"external_gb": external, "slots_gb": slots, "system_other_gb": used - external - slots}


def _inline_hash(tag: str) -> str:
    content = _PAGE_HTML.split(f"<{tag}>", 1)[1].split(f"</{tag}>", 1)[0]
    digest = base64.b64encode(hashlib.sha256(content.encode()).digest()).decode("ascii")
    return f"'sha256-{digest}'"


_CSP = (
    f"default-src 'none'; script-src {_inline_hash('script')}; style-src {_inline_hash('style')}; "
    "connect-src 'self'; img-src 'self' blob:; media-src 'self' blob:; "
    "frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
)
PUBLIC_PHASE = re.compile(
    r"starting|completed|failed|generating|transcribing|synthesizing|recognizing text|"
    r"submitting video|downloading video|loading image model|denoising \d+/\d+|"
    r"submitting ComfyUI workflow|waiting for ComfyUI workflow|ComfyUI outputs verified|mock inference",
)
JOB_FIELDS = {
    "id", "model_id", "modality", "status", "created_at", "updated_at", "progress",
}
MEDIA_TYPES = {
    ".png": "image/png",
    ".jpg": "image/jpeg",
    ".jpeg": "image/jpeg",
    ".webp": "image/webp",
    ".mp4": "video/mp4",
    ".mov": "video/quicktime",
    ".wav": "audio/wav",
    ".mp3": "audio/mpeg",
    ".m4a": "audio/mp4",
}


class RevealRequest(BaseModel):
    path: str | None = None


def _require_local_reveal(request: Request) -> None:
    url = request.url
    origin = f"{url.scheme}://{url.netloc}"
    if (
        url.scheme not in {"http", "https"} or url.hostname not in {"127.0.0.1", "localhost"}
        or "@" in url.netloc
        or any(site != "same-origin" for site in request.headers.getlist("sec-fetch-site"))
        or any(value != origin for value in request.headers.getlist("origin"))
    ):
        raise HTTPException(403, "Finder reveal requires a same-origin loopback request")


def _output_target(
    storage: StorageConfig, guard: VolumeGuard, path: str | None,
) -> tuple[Path, stat_result]:
    status = guard.status()
    if not status.healthy:
        raise HTTPException(503, status.message)

    try:
        root = storage.outputs_root.resolve()
        external = storage.external_root.resolve()
        candidate = Path(path) if path is not None else root
        if not candidate.is_absolute() or ".." in candidate.parts:
            raise HTTPException(403, "Output path must be absolute and cannot contain '..'")
        target = candidate.resolve()
        if root == external or not root.is_relative_to(external) or not target.is_relative_to(root):
            raise HTTPException(403, "Path is outside the configured SSD output directory")
        return target, target.stat()
    except (FileNotFoundError, NotADirectoryError) as exc:
        raise HTTPException(404, "Output path does not exist") from exc
    except (OSError, RuntimeError, ValueError) as exc:
        raise HTTPException(403, "Output path cannot be accessed") from exc


def _job_summary(job: JobRecord, output_root: Path) -> dict:
    summary = job.model_dump(mode="json", include=JOB_FIELDS)
    result = job.result or {}
    paths = [result.get("path")]
    for key in ("data", "artifacts"):
        items = result.get(key)
        if isinstance(items, list):
            paths.extend(item.get("path") or item.get("url") for item in items if isinstance(item, dict))
    summary["output_paths"] = [
        val for val in dict.fromkeys(val for val in paths if isinstance(val, str))
        if Path(val).is_absolute() and ".." not in Path(val).parts and Path(val).is_relative_to(output_root)
    ]
    summary["phase"] = job.phase if job.phase and PUBLIC_PHASE.fullmatch(job.phase) else job.status.value
    summary["error"] = "Engine job failed" if job.status == JobStatus.FAILED else None
    return summary


async def status_events(
    status: Callable[[], Awaitable[dict]], jobs: JobQueue, output_root: Path, interval: float,
) -> AsyncIterator[str]:
    # StreamingResponse cancels this generator (including its sleep) on disconnect.
    while True:
        snapshot, recent = await asyncio.gather(status(), jobs.list_jobs(limit=50))
        payload = jsonable_encoder({"status": snapshot, "jobs": [_job_summary(job, output_root) for job in recent]})
        state = payload["status"]
        state["volume"].pop("message", None)
        for slot in state["scheduler"]["loaded_slots"]:
            slot["model"] = {"id": slot["model"]["id"]}
        yield f"event: status\ndata: {json.dumps(payload, ensure_ascii=False)}\n\n"
        await asyncio.sleep(interval)


def install_dashboard(
    app: FastAPI, status: Callable[[], Awaitable[dict]], jobs: JobQueue, storage: StorageConfig,
    volume_guard: VolumeGuard, interval: float,
) -> None:
    @app.get("/", include_in_schema=False)
    @app.get("/dashboard", include_in_schema=False)
    async def dashboard():
        return HTMLResponse(_PAGE_HTML, headers={
            "Content-Security-Policy": _CSP,
            "X-Content-Type-Options": "nosniff",
        })

    @app.get("/api/events")
    async def events():
        return StreamingResponse(
            status_events(status, jobs, storage.outputs_root, interval), media_type="text/event-stream",
            headers={"Cache-Control": "no-store", "X-Accel-Buffering": "no"},
        )

    @app.post("/api/outputs/reveal")
    async def reveal_output(body: RevealRequest, request: Request):
        _require_local_reveal(request)
        target, info = await asyncio.to_thread(_output_target, storage, volume_guard, body.path or None)
        if stat.S_ISREG(info.st_mode):
            args = ("-R", str(target))
        elif stat.S_ISDIR(info.st_mode):
            args = (str(target),)
        else:
            raise HTTPException(403, "Finder reveal requires a file or directory")

        try:
            process = await asyncio.create_subprocess_exec("/usr/bin/open", *args)
            code = await process.wait()
        except OSError as exc:
            raise HTTPException(502, f"Could not open Finder for {target}") from exc
        if code != 0:
            raise HTTPException(502, f"Finder could not reveal {target} (open exited with {code})")
        return {"ok": True, "path": str(target)}

    @app.get("/api/outputs/file")
    async def output_file(path: str):
        target, info = await asyncio.to_thread(_output_target, storage, volume_guard, path)
        media_type = MEDIA_TYPES.get(target.suffix.lower())
        if not stat.S_ISREG(info.st_mode) or media_type is None:
            raise HTTPException(403, "Preview requires a regular image, video, or audio file")
        return FileResponse(target, stat_result=info, media_type=media_type, headers={
            "X-Content-Type-Options": "nosniff",
            "Cache-Control": "no-store",
        })
