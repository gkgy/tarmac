"""Proxy routes for the cooperative local Laya-MLX System-One decision service."""

import asyncio
import json
import logging
import os
import re
import sys
import time
from ipaddress import IPv4Address, IPv4Network, ip_address, ip_network
from pathlib import Path
from urllib.parse import urlsplit

import httpx
from fastapi import FastAPI, HTTPException, Request, Response

from tarmac.core.activity import metadata
from tarmac.core.scheduler import (
    AdapterOperationError,
    AdapterUnavailableError,
    MemoryLeaseScheduler,
)
from tarmac.models import Modality, ModelCatalog, ModelSpec, ResidencyTier

logger = logging.getLogger(__name__)

DEFAULT_BASE_URL = "http://127.0.0.1:18088"
DEFAULT_LAUNCHD_LABEL = "local.tarmac.laya-jev"
MAX_SYSTEMONE_BYTES = 8 * 1024 * 1024
UPSTREAM_TIMEOUT = 60.0
CONNECT_TIMEOUT = 2.0
KICKSTART_TIMEOUT = 3.0
READY_TIMEOUT = 6.0
READY_POLL_INTERVAL = 0.2

_CALL_QUESTION_RE = re.compile(r"^(?:call|result)_t\d+$")
_PASSTHROUGH_HEADERS = ("server-timing", "x-inference-time-ms")
_MDNS_LOCAL_RE = re.compile(
    r"^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*\.local$"
)
_PRIVATE_IPV4_NETS = (
    ip_network("10.0.0.0/8"),
    ip_network("172.16.0.0/12"),
    IPv4Network((0xC0A80000, 16)),  # RFC 1918 16-bit private block
    ip_network("169.254.0.0/16"),
)


def _is_loopback_host(host: str | None) -> bool:
    if not host:
        return False
    if host.casefold() == "localhost":
        return True
    try:
        return ip_address(host).is_loopback
    except ValueError:
        return False


def _allowed_service_host(host: str | None) -> bool:
    if not host:
        return False
    lowered = host.casefold()
    if lowered == "localhost" or _MDNS_LOCAL_RE.fullmatch(lowered):
        return True
    try:
        addr = ip_address(host)
    except ValueError:
        return False
    if addr.is_loopback:
        return True
    return isinstance(addr, IPv4Address) and any(addr in net for net in _PRIVATE_IPV4_NETS)


def _service_base_url(raw: object) -> str:
    if not isinstance(raw, str) or not raw.strip():
        return DEFAULT_BASE_URL
    try:
        parsed = urlsplit(raw.strip())
        port = parsed.port
    except ValueError:
        return DEFAULT_BASE_URL
    if (
        parsed.scheme != "http"
        or not _allowed_service_host(parsed.hostname)
        or (port is not None and port <= 0)
        or parsed.username is not None
        or parsed.password is not None
        or parsed.path not in {"", "/"}
        or parsed.query
        or parsed.fragment
    ):
        return DEFAULT_BASE_URL
    host = f"[{parsed.hostname}]" if ":" in (parsed.hostname or "") else parsed.hostname
    return f"http://{host}:{port or 80}"


def _resolve_target(catalog: ModelCatalog) -> tuple[ModelSpec, str, str]:
    for model in catalog.models:
        if model.engine == "laya_mlx" or model.modality == Modality.DECISION:
            base_url = _service_base_url(model.engine_config.get("base_url"))
            label = model.engine_config.get("launchd_label")
            launchd_label = label.strip() if isinstance(label, str) and label.strip() else DEFAULT_LAUNCHD_LABEL
            return model, base_url, launchd_label
    fallback = ModelSpec(
        id="laya-mlx-systemone",
        name="Laya System-One 决策核 · MLX FP16 · Laya",
        modality=Modality.DECISION,
        engine="laya_mlx",
        path=Path("~/.local/share/laya-jev/models"),
        est_ram_gb=0.95,
        tier=ResidencyTier.MICRO,
        idle_ttl_sec=600,
        policy="pinned_coop",
        allocation="pinned_coop",
        quantization="FP16",
        requires_external_ssd=False,
        tags=["decision", "router", "jev"],
    )
    return fallback, DEFAULT_BASE_URL, DEFAULT_LAUNCHD_LABEL


async def _read_bounded_json(request: Request) -> tuple[bytes, dict]:
    raw = bytearray()
    async for chunk in request.stream():
        if len(raw) + len(chunk) > MAX_SYSTEMONE_BYTES:
            raise HTTPException(413, "System-One request body exceeds size limit")
        raw.extend(chunk)
    try:
        parsed = json.loads(raw)
    except ValueError as exc:
        raise HTTPException(400, "Expected valid JSON for System-One request") from exc
    if not isinstance(parsed, dict):
        raise HTTPException(400, "Expected a JSON object for System-One request")
    return bytes(raw), parsed


def _summary_title(path: str, payload: dict) -> tuple[str, str]:
    if path.endswith("/batch"):
        requests = payload.get("requests")
        count = len(requests) if isinstance(requests, list) else 0
        return "System-One 批量决策", f"batch · {count} 项" if count else "batch"
    questions = payload.get("questions")
    if isinstance(questions, dict) and questions:
        is_compaction = all(isinstance(k, str) and _CALL_QUESTION_RE.match(k) for k in questions)
        if is_compaction:
            return "上下文瘦身", f"fast-jev · {len(questions)} 项决策"
        return "System-One 决策", f"systemone · {len(questions)} 项决策"
    return "System-One 决策", "systemone"


async def _health_ready(client: httpx.AsyncClient, base_url: str) -> bool:
    try:
        response = await client.get(f"{base_url}/health", timeout=1.0)
        return response.is_success
    except httpx.HTTPError:
        return False


async def _kickstart_launchd(label: str) -> bool:
    if sys.platform != "darwin" or not label:
        return False
    target = f"gui/{os.getuid()}/{label}"
    try:
        proc = await asyncio.create_subprocess_exec(
            "/bin/launchctl", "kickstart", target,
            stdout=asyncio.subprocess.DEVNULL,
            stderr=asyncio.subprocess.PIPE,
        )
        _, stderr = await asyncio.wait_for(proc.communicate(), timeout=KICKSTART_TIMEOUT)
    except (OSError, TimeoutError) as exc:
        logger.warning("Failed to kickstart %s: %s", target, exc)
        return False
    if proc.returncode != 0:
        detail = stderr.decode("utf-8", errors="replace").strip().splitlines()
        logger.warning("launchctl kickstart %s exited %s: %s", target, proc.returncode, detail[0] if detail else "")
        return False
    return True


def install_systemone(app: FastAPI, catalog: ModelCatalog, scheduler: MemoryLeaseScheduler) -> None:
    kickstart_lock = asyncio.Lock()

    async def ensure_ready(client: httpx.AsyncClient, base_url: str, launchd_label: str) -> bool:
        async with kickstart_lock:
            if await _health_ready(client, base_url):
                return True
            if not await _kickstart_launchd(launchd_label):
                return False
            deadline = time.monotonic() + READY_TIMEOUT
            while time.monotonic() < deadline:
                if await _health_ready(client, base_url):
                    return True
                await asyncio.sleep(READY_POLL_INTERVAL)
            return False

    async def forward(request: Request, path: str) -> Response:
        raw, parsed = await _read_bounded_json(request)
        model, base_url, launchd_label = _resolve_target(catalog)
        operation, default_title = _summary_title(path, parsed)
        info = dict(metadata.get() or {})
        custom_title = bool(info.get("title"))
        info.setdefault("source", "pi-fast-jev")
        info["operation"] = operation
        if not custom_title:
            info["title"] = default_title
        token = metadata.set(info)
        started = time.perf_counter()
        try:
            with scheduler.activity.track(model, {}) as row:
                row["state"] = "running"
                headers = {"content-type": "application/json"}
                async with httpx.AsyncClient(
                    trust_env=False,
                    timeout=httpx.Timeout(UPSTREAM_TIMEOUT, connect=CONNECT_TIMEOUT),
                ) as client:
                    try:
                        upstream = await client.post(f"{base_url}{path}", content=raw, headers=headers)
                    except httpx.ConnectError:
                        if not _is_loopback_host(urlsplit(base_url).hostname):
                            raise AdapterUnavailableError(
                                f"Laya-MLX System-One service at {base_url} is unavailable"
                            ) from None
                        ready = await ensure_ready(client, base_url, launchd_label)
                        if not ready:
                            raise AdapterUnavailableError(
                                f"Laya-MLX System-One service at {base_url} is unavailable (launchd={launchd_label})"
                            ) from None
                        try:
                            upstream = await client.post(f"{base_url}{path}", content=raw, headers=headers)
                        except httpx.ConnectError as exc:
                            raise AdapterUnavailableError(
                                f"Laya-MLX System-One service at {base_url} remained unreachable after kickstart"
                            ) from exc
                        except httpx.HTTPError as exc:
                            raise AdapterOperationError(
                                f"Laya-MLX System-One upstream error at {base_url}{path}: {exc}"
                            ) from exc
                    except httpx.HTTPError as exc:
                        raise AdapterOperationError(
                            f"Laya-MLX System-One upstream error at {base_url}{path}: {exc}"
                        ) from exc

                duration_ms = (time.perf_counter() - started) * 1000.0
                if not custom_title:
                    suffix = f"{duration_ms:.1f}ms" if duration_ms < 10 else f"{round(duration_ms)}ms"
                    row["title"] = f"{default_title} · {suffix}"
                if upstream.status_code >= 500:
                    row["state"] = "failed"
                out_headers = {
                    "X-Tarmac-Duration-Ms": f"{duration_ms:.2f}",
                    "X-Tarmac-Source": row["source"],
                }
                for key in _PASSTHROUGH_HEADERS:
                    if key in upstream.headers:
                        out_headers[key] = upstream.headers[key]
                return Response(
                    content=upstream.content,
                    status_code=upstream.status_code,
                    media_type=upstream.headers.get("content-type", "application/json"),
                    headers=out_headers,
                )
        finally:
            metadata.reset(token)

    @app.post("/v1/systemone")
    async def systemone(request: Request) -> Response:
        return await forward(request, "/v1/systemone")

    @app.post("/v1/systemone/batch")
    async def systemone_batch(request: Request) -> Response:
        return await forward(request, "/v1/systemone/batch")
