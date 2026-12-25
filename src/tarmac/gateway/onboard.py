import asyncio
import fcntl
from contextlib import contextmanager
from pathlib import Path
from typing import Literal

import yaml
from fastapi import Depends, HTTPException
from pydantic import BaseModel, ConfigDict, Field

from tarmac.config import MemoryConfig, config_directory
from tarmac.core.external import probe_targets
from tarmac.core.reclaim import reclaim_services
from tarmac.models import ModelCatalog, ModelSpec
from tarmac.registry import branding, naming
from tarmac.registry.agent import TOOLS, clients, connect_agent, mcp_connections
from tarmac.registry.connect import ConnectError, _atomic_write
from tarmac.registry.onboard import SOURCES, discover


class Scan(BaseModel):
    model_config = ConfigDict(extra="forbid")
    sources: list[str] | None = None
    extra_paths: list[str] = Field(default_factory=list, max_length=64)


class Onboard(Scan):
    ids: list[str] | None = None
    mode: Literal["merge", "replace"] = "merge"
    dry_run: bool = False


class Policy(BaseModel):
    model_id: str | None = None
    policy: Literal["pinned_coop", "interactive", "background"] | None = None
    soft_budget_gb: float | None = None
    hard_budget_gb: float | None = None


class Naming(BaseModel):
    model_config = ConfigDict(extra="forbid")
    badge_style: branding.Badge | None = None
    verbosity: branding.Verbosity | None = None
    model_id: str | None = None
    custom_alias: str | None = Field(default=None, max_length=120)
    sync: bool = False
    dry_run: bool = False
    rollback: bool = False


class Branding(BaseModel):
    style: branding.BrandStyle


class Connect(BaseModel):
    target: Literal["pi", "claude", "codex", "cursor", "opencode", "generic", "harness"]
    apply: bool = False


def as_model(item, memory):
    tier = ("micro" if item["policy"] == "pinned_coop" else
            "exclusive" if item["est_ram_gb"] > memory.soft_budget_gb else "warm")
    return ModelSpec(**item, tier=tier, requires_external_ssd=item["path"].startswith("/Volumes/"),
                     idle_ttl_sec=0 if item["allocation"] != "on_demand" else 300)


def locations(model):
    paths = [model.path]
    cfg = model.engine_config
    if prepared := cfg.get("prepared_model_path"):
        paths.append(Path(prepared))
    if model.path.is_dir() and model.engine == "llama_cpp":
        if chosen := cfg.get("model_file"):
            paths.append(model.path / chosen)
        else:
            files = [p for p in model.path.glob("*.gguf") if not p.name.startswith("mmproj")]
            if len(files) == 1:
                paths += files
    return {(model.engine, p.expanduser().resolve()) for p in paths}


@contextmanager
def locked(directory):
    directory.mkdir(mode=0o700, exist_ok=True, parents=True)
    with (directory / ".catalog.lock").open("a") as stream:
        fcntl.flock(stream, fcntl.LOCK_EX)
        yield


def write_yaml(path, data):
    _atomic_write(path, yaml.safe_dump(data, sort_keys=False, allow_unicode=True).encode())


def install(app, config, catalog, scheduler, aliases, require_local):
    from fastapi import APIRouter
    router = APIRouter(prefix="/api/onboard", dependencies=[Depends(require_local)])

    async def scan(body):
        try:
            return await asyncio.to_thread(discover, sources=body.sources, extra_paths=body.extra_paths, memory=config.memory)
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from exc

    @router.get("/info")
    def info():
        return {"sources": SOURCES, "clients": clients(Path.home()), "tools": TOOLS, "mcp": "stdio", "mcp_connections": mcp_connections(),
                "branding_style": config.branding_style,
                "previews": {s: next(iter(branding.names(catalog, s).values()), "") for s in branding.STYLES},
                "welcome": not catalog.models, "command": "tarmac mcp", "memory": config.memory}

    @router.post("/scan")
    async def scan_models(body: Scan):
        return await scan(body)

    def refresh(data):
        catalog.models = data.models
        scheduler.models = {m.id: m for m in data.models}
        scheduler._external_cache = None
        aliases.clear()
        aliases.update(branding.aliases(data, config))

    def existing(path):
        if path.exists():
            raw = yaml.safe_load(path.read_bytes())
            ModelCatalog.model_validate(raw)
            return raw
        return {"models": []}

    @router.post("/apply")
    async def apply(body: Onboard):
        items = (await scan(body))["candidates"]
        ids = {item["id"] for item in items} if body.ids is None else set(body.ids)
        if missing := ids - {i["id"] for i in items}:
            raise HTTPException(422, f"Missing scan candidates: {sorted(missing)}")
        directory = config_directory()
        async with scheduler._transition:
            if body.mode == "replace" and not body.dry_run and await app.state.jobs.has_outstanding():
                raise HTTPException(409, "Wait for queued and running jobs before replacing the catalog")
            with locked(directory):
                path = directory / "models.yaml"
                raw = existing(path)
                previous = ModelCatalog.model_validate(raw)
                rows = list(raw["models"]) if body.mode == "merge" else []
                known_paths = set().union(*(locations(m) for m in previous.models)) if rows else set()
                known_ids = {r["id"] for r in rows}
                added, skipped = [], []
                for i in items:
                    if i["id"] not in ids:
                        continue
                    m = as_model(i, config.memory)
                    loc = locations(m)
                    if m.id in known_ids or loc & known_paths:
                        skipped.append(m.id)
                    else:
                        rows.append(m.model_dump(mode="json", exclude_none=True))
                        known_paths.update(loc)
                        known_ids.add(m.id)
                        added.append(m.id)
                updated = ModelCatalog.model_validate({"models": rows})
                if not body.dry_run:
                    after = {m.id: m for m in updated.models}
                    if any(after.get(k) != slot.model for k, slot in scheduler._slots.items()):
                        raise HTTPException(409, "Unload affected models before replacing the catalog")
                    settings = directory / "tarmac.yaml"
                    if not settings.exists() and not (directory / "legion.yaml").exists():
                        write_yaml(settings, config.model_dump(mode="json"))
                    if rows != raw["models"] or not path.exists():
                        write_yaml(path, raw | {"models": rows})
                    refresh(updated)
                return {"added": added, "skipped": skipped, "count": len(rows), "dry_run": body.dry_run}

    @router.post("/policy")
    async def policy(body: Policy):
        directory = config_directory()
        if bool(body.model_id) != bool(body.policy):
            raise HTTPException(422, "model_id and policy must be supplied together")
        budgets = body.model_dump(include={"soft_budget_gb", "hard_budget_gb"}, exclude_none=True)
        if bool(budgets) == bool(body.policy):
            raise HTTPException(422, "Choose one model policy or a global budget change")
        async with scheduler._transition:
            with locked(directory):
                if budgets:
                    memory = config.memory.model_dump() | budgets
                    if "hard_budget_gb" in budgets:
                        max_reserve = round(max(0.0, memory["total_system_gb"] - memory["hard_budget_gb"]), 2)
                        memory["system_reserve_gb"] = min(memory["system_reserve_gb"], max_reserve)
                    try:
                        validated = MemoryConfig.model_validate(memory)
                    except ValueError as exc:
                        raise HTTPException(422, str(exc)) from exc
                    if scheduler.status()["allocated_gb"] > validated.hard_budget_gb:
                        raise HTTPException(409, "Loaded models exceed requested hard limit")
                    path = directory / "tarmac.yaml"
                    raw = yaml.safe_load(path.read_bytes()) if path.exists() else config.model_dump(mode="json")
                    write_yaml(path, raw | {"memory": memory})
                    config.memory = scheduler.config = validated
                    return {"memory": validated}
                if body.model_id in scheduler._slots:
                    raise HTTPException(409, "Unload this model before changing its policy")
                path = directory / "models.yaml"
                raw = existing(path)
                for m in raw["models"]:
                    if m["id"] == body.model_id:
                        if body.policy == "pinned_coop" and m["est_ram_gb"] > config.memory.micro_budget_gb:
                            raise HTTPException(422, "Model exceeds cooperative budget")
                        m["policy"] = body.policy
                        m["tier"] = ("micro" if body.policy == "pinned_coop" else
                                     "exclusive" if m["est_ram_gb"] > config.memory.soft_budget_gb else "warm")
                        m["idle_ttl_sec"] = 0 if body.policy == "pinned_coop" else m.get("idle_ttl_sec") or 300
                        updated = ModelCatalog.model_validate(raw)
                        write_yaml(path, raw)
                        refresh(updated)
                        return {"model_id": body.model_id, "policy": body.policy}
                raise HTTPException(404, "Unknown model")

    @app.post("/api/naming", dependencies=[Depends(require_local)])
    async def configure_naming(body: Naming):
        if body.custom_alias is not None and not body.model_id:
            raise HTTPException(422, "custom_alias requires model_id")
        directory = config_directory()
        async with scheduler._transition:
            with locked(directory):
                try:
                    result = naming.configure(catalog, config, directory, body)
                except (ConnectError, OSError, ValueError, yaml.YAMLError) as exc:
                    raise HTTPException(409, str(exc)) from exc
                if not body.dry_run:
                    aliases.clear()
                    aliases.update(branding.aliases(catalog, config))
                return result

    @app.get("/api/naming", dependencies=[Depends(require_local)])
    async def read_naming():
        return await configure_naming(Naming(dry_run=True))

    @router.post("/branding")
    async def brand(body: Branding):
        style = "prefix_full" if body.style == "prefix" else body.style
        result = await configure_naming(Naming(badge_style=style))
        return result | {"branding_style": body.style}

    @router.post("/connect")
    def connect(body: Connect):
        try:
            return connect_agent(body.target, catalog, body.apply)
        except (OSError, ValueError, ConnectError) as exc:
            raise HTTPException(409, str(exc)) from exc

    @router.post("/clear")
    async def clear():
        evicted = await scheduler.evict_all(include_micro=False)
        async with scheduler._transition:
            services = await scheduler.external_services(fresh=True)
            manual = [s for s in services if s.name == "Splash" and s.category == "cooperative" and s.pid and s.residency == "loaded"]
            _, keys = probe_targets(catalog.models)
            return {"evicted": evicted, "external": await reclaim_services(manual, keys, False) if manual else []}

    app.include_router(router)

