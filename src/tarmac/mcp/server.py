import argparse
import os
from collections.abc import AsyncIterator
from contextlib import AsyncExitStack, asynccontextmanager
from typing import Annotated, Any, Literal
from urllib.parse import quote, unquote, urlsplit

import httpx
from mcp.server.fastmcp import Context, FastMCP
from pydantic import Field

from tarmac.config import load_model_catalog, load_tarmac_config
from tarmac.core.launcher import dashboard_url
from tarmac.gateway.app import create_app
from tarmac.models import Modality
from tarmac.registry.agent import mcp_session

DEFAULT_BASE_URL = "http://127.0.0.1:19000"


class HttpTarmacClient:
    def __init__(self, client: httpx.AsyncClient):
        self._client = client

    @staticmethod
    async def _check(response: httpx.Response) -> None:
        if response.is_success:
            return
        await response.aread()
        message = None
        try:
            body = response.json()
            if isinstance(body, dict):
                error = body.get("error")
                message = error.get("message") if isinstance(error, dict) else body.get("detail")
        except ValueError:
            message = None
        raise ValueError(f"Tarmac HTTP {response.status_code}: {message or response.reason_phrase}")

    async def request(self, method: str, path: str, **kwargs) -> Any:
        try:
            response = await self._client.request(method, path, **kwargs)
        except httpx.RequestError as exc:
            raise ValueError(f"Tarmac request failed ({type(exc).__name__}) for {path}") from None
        await self._check(response)
        return response.json()

    async def speak(self, payload: dict) -> dict[str, Any]:
        try:
            async with self._client.stream("POST", "/v1/audio/speech", json=payload) as response:
                await self._check(response)
                path = response.headers.get("x-tarmac-output-path") or response.headers.get(
                    "x-legion-output-path",
                )
                if not path:
                    raise ValueError("Tarmac speech response is missing the saved WAV path")
                return {
                    "path": unquote(path),
                    "media_type": response.headers["content-type"],
                    "bytes": int(response.headers["content-length"]),
                }
        except httpx.RequestError as exc:
            raise ValueError(f"Tarmac speech request failed ({type(exc).__name__})") from None


def _payload(**values: Any) -> dict[str, Any]:
    return {key: value for key, value in values.items() if value is not None}


def _origin(base_url: str) -> str:
    url = urlsplit(base_url)
    if (
        url.scheme not in {"http", "https"} or not url.hostname or url.port == 0
        or url.username is not None or url.password is not None
        or url.query or url.fragment or url.path not in {"", "/"}
    ):
        raise ValueError("TARMAC_BASE_URL must be an HTTP origin without credentials")
    return base_url.rstrip("/")


def build_server(*, direct: bool = False, base_url: str | None = None) -> FastMCP:
    @asynccontextmanager
    async def lifespan(_server: FastMCP) -> AsyncIterator[HttpTarmacClient]:
        async with AsyncExitStack() as stack:
            config = load_tarmac_config() if direct else None
            if config and not config.shared_gateway:
                # Direct workers must not claim jobs from the daemon's queue.
                path = config.database.path
                config.database.path = path.with_name(f"{path.stem}-mcp{path.suffix}")
                gateway = create_app(config, load_model_catalog())
                await stack.enter_async_context(gateway.router.lifespan_context(gateway))
                transport = httpx.ASGITransport(app=gateway)
                origin = DEFAULT_BASE_URL
            else:
                transport = None
                default = dashboard_url(config.server) if config else DEFAULT_BASE_URL
                origin = _origin(base_url or os.environ.get("TARMAC_BASE_URL", default))
            client = await stack.enter_async_context(httpx.AsyncClient(
                base_url=origin, transport=transport, trust_env=False, timeout=3600,
                headers={"X-Tarmac-Source": "tarmac-mcp"},
            ))
            with mcp_session():
                yield HttpTarmacClient(client)

    server = FastMCP("Tarmac", lifespan=lifespan)

    def backend(ctx: Context) -> HttpTarmacClient:
        return ctx.request_context.lifespan_context

    @server.tool()
    async def tarmac_status(ctx: Context) -> dict[str, Any]:
        """Read the host memory and swap, external SSD health, model leases, budgets, and queued job count."""
        status = await backend(ctx).request("GET", "/api/status")
        for slot in status["scheduler"]["loaded_slots"]:
            slot["model"].pop("engine_config", None)
        return status

    @server.tool()
    async def tarmac_list_models(ctx: Context, modality: Modality | None = None) -> dict[str, Any]:
        """List registered local models and optionally filter by modality."""
        params = {} if modality is None else {"modality": modality}
        return await backend(ctx).request("GET", "/api/models", params=params)

    @server.tool()
    async def tarmac_scan_models(ctx: Context, sources: list[str] | None = None,
                                 extra_paths: list[str] | None = None) -> dict[str, Any]:
        """Discover local models and preview their recommended allocation without loading weights."""
        return await backend(ctx).request("POST", "/api/onboard/scan", json=_payload(sources=sources, extra_paths=extra_paths))

    @server.tool()
    async def tarmac_onboard_models(ctx: Context, ids: list[str] | None = None, sources: list[str] | None = None,
                                    extra_paths: list[str] | None = None, mode: Literal["merge", "replace"] = "merge",
                                    dry_run: bool = False) -> dict[str, Any]:
        """Register selected scan IDs, or all candidates. Replace discards entries outside the selection."""
        return await backend(ctx).request("POST", "/api/onboard/apply", json=_payload(
            ids=ids, sources=sources, extra_paths=extra_paths, mode=mode, dry_run=dry_run))

    @server.tool()
    async def tarmac_set_model_policy(ctx: Context, model_id: str | None = None,
                                      policy: Literal["pinned_coop", "interactive", "background"] | None = None,
                                      soft_budget_gb: float | None = None, hard_budget_gb: float | None = None) -> dict[str, Any]:
        """Change one model's allocation priority or the host memory budget."""
        return await backend(ctx).request("POST", "/api/onboard/policy", json=_payload(
            model_id=model_id, policy=policy, soft_budget_gb=soft_budget_gb, hard_budget_gb=hard_budget_gb))

    @server.tool()
    async def tarmac_manage_runway(ctx: Context, action: Literal["load", "unload", "evict_all"],
                                   model_id: str | None = None) -> dict[str, Any]:
        """Load or unload one model, or explicitly clear the runway and release idle Splash weights."""
        if action == "evict_all" and model_id is None:
            return await backend(ctx).request("POST", "/api/onboard/clear", json={})
        if not model_id or action == "evict_all":
            raise ValueError("Supply a model ID for load/unload only")
        return await backend(ctx).request("POST", f"/api/models/{quote(model_id, safe='')}/{action}")

    @server.tool()
    async def tarmac_configure_naming(ctx: Context,
            badge_style: Literal["prefix_full", "plane_icon", "base_first", "classic", "status_tag"] | None = None,
            verbosity: Literal["full", "compact", "ultra_short"] | None = None, model_id: str | None = None,
            custom_alias: str | None = None, sync: bool = False, dry_run: bool = True, rollback: bool = False) -> dict[str, Any]:
        """Preview, apply or roll back published model names and optionally sync registered clients."""
        return await backend(ctx).request("POST", "/api/naming", json=_payload(
            badge_style=badge_style, verbosity=verbosity, model_id=model_id, custom_alias=custom_alias,
            sync=sync, dry_run=dry_run, rollback=rollback))

    @server.tool()
    async def tarmac_connect_agent(ctx: Context, target: Literal["pi", "codex", "claude", "cursor", "opencode", "generic", "harness"],
                                   apply: bool = False) -> dict[str, Any]:
        """Preview or install this client's Tarmac MCP configuration and Skill."""
        return await backend(ctx).request("POST", "/api/onboard/connect", json={"target": target, "apply": apply})

    @server.tool()
    async def tarmac_doctor(ctx: Context, check_remote: bool = False) -> dict[str, Any]:
        """Inspect installed engines, storage and model budgets with optional remote version checks."""
        return await backend(ctx).request("GET", "/api/engines/doctor", params={"check_remote": check_remote})

    @server.tool()
    async def tarmac_upgrade_plan(
        ctx: Context, engine: str | None = None, check_remote: bool = False,
    ) -> dict[str, Any]:
        """Preview upgrade and rollback steps for one engine or all ten engines."""
        return await backend(ctx).request(
            "GET", "/api/engines/upgrades", params=_payload(engine=engine, check_remote=check_remote),
        )

    @server.tool()
    async def tarmac_chat(
        ctx: Context, model: str, prompt: str | None = None, messages: list[dict[str, Any]] | None = None,
        temperature: Annotated[float | None, Field(ge=0, le=2)] = None,
        max_tokens: Annotated[int | None, Field(gt=0)] = None,
    ) -> dict[str, Any]:
        """Run non-streaming chat on a local LLM or VLM. Supply one prompt or a list of chat messages."""
        if (prompt is None) == (messages is None) or prompt == "" or messages == []:
            raise ValueError("Provide either a nonempty prompt or a nonempty list of messages")
        if messages is None:
            messages = [{"role": "user", "content": prompt}]
        return await backend(ctx).request(
            "POST", "/v1/chat/completions",
            json=_payload(model=model, messages=messages, temperature=temperature, max_tokens=max_tokens),
        )

    @server.tool()
    async def tarmac_generate_image(
        ctx: Context, model: str, prompt: str, size: str = "2048x2048", n: Annotated[int, Field(ge=1)] = 1,
        seed: int | None = None, steps: Annotated[int | None, Field(gt=0)] = None,
    ) -> dict[str, Any]:
        """Generate images with a prompt-based image model. Returns the generated image records."""
        return await backend(ctx).request(
            "POST", "/v1/images/generations",
            json=_payload(model=model, prompt=prompt, size=size, n=n, seed=seed, steps=steps),
        )

    @server.tool()
    async def tarmac_transcribe(ctx: Context, model: str, path: str) -> dict[str, Any]:
        """Transcribe an audio file at a local path on the Tarmac host."""
        return await backend(ctx).request("POST", "/v1/audio/transcriptions", json={"model": model, "path": path})

    @server.tool()
    async def tarmac_speak(
        ctx: Context, model: str, text: str, voice: str = "bright-male", instruct: str | None = None,
    ) -> dict[str, Any]:
        """Synthesize speech and return the local WAV path, media type, and byte count."""
        return await backend(ctx).speak(_payload(model=model, input=text, voice=voice, instruct=instruct))

    @server.tool()
    async def tarmac_generate_video(
        ctx: Context, model: str, prompt: str, seconds: Annotated[int, Field(ge=1, le=15)] = 5,
        steps: Annotated[int, Field(gt=0)] = 6, size: str | None = None, first_frame_path: str | None = None,
        reference_paths: list[str] | None = None, forced_audio_path: str | None = None,
    ) -> dict[str, Any]:
        """Queue a video generation job. Returns a job ID and its initial status."""
        job = await backend(ctx).request(
            "POST", "/v1/videos/generations", json=_payload(
                model=model, prompt=prompt, seconds=seconds, steps=steps, size=size, async_mode=True,
                first_frame_path=first_frame_path, reference_paths=reference_paths,
                forced_audio_path=forced_audio_path,
            ),
        )
        return {"job_id": job["id"], "status": job["status"]}

    @server.tool()
    async def tarmac_ocr(ctx: Context, model: str, path: str, prompt: str | None = None) -> dict[str, Any]:
        """Extract text from an image at a local path with an optional OCR instruction."""
        return await backend(ctx).request("POST", "/v1/ocr", json=_payload(model=model, path=path, prompt=prompt))

    @server.tool()
    async def tarmac_job_status(ctx: Context, job_id: str) -> dict[str, Any]:
        """Read a queued job's status, progress, phase, result, or error."""
        return await backend(ctx).request("GET", f"/api/jobs/{quote(job_id, safe='')}")

    @server.tool()
    async def tarmac_evict_memory(ctx: Context, model_id: str | None = None, include_micro: bool = False) -> dict[str, Any]:
        """Evict one model or all idle-eligible models. Include micro models in bulk eviction on request."""
        if model_id is not None:
            return await backend(ctx).request("POST", f"/api/models/{quote(model_id, safe='')}/unload")
        return await backend(ctx).request("POST", "/api/memory/evict-all", params={"include_micro": include_micro})

    return server


def main() -> None:
    parser = argparse.ArgumentParser(description="Run Tarmac's MCP server over stdio.")
    parser.add_argument("--direct", action="store_true", help="Run the scheduler and job worker in this process.")
    args = parser.parse_args()
    build_server(direct=args.direct).run(transport="stdio")
