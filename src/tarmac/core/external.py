"""Read-only status probes for well-known local services outside Tarmac."""

import asyncio
import json
import re
from collections.abc import Collection
from pathlib import Path
from urllib.parse import urlsplit

import httpx

from tarmac.core.process_probe import ProcessSnapshot, process_snapshot
from tarmac.models import ExternalServiceStatus, ModelSpec, Residency

LEGACY_PORTS = {
    8000: "Splash",
    8420: "H3cApp",
    8188: "ComfyUI",
    8080: "PolyStrata",
    18083: "llama-server",
    18084: "Strata",
    18085: "Strata",
    18086: "Strata",
    18765: "oMLX",
    18766: "pi-local-switch",
    18088: "Laya-MLX",
    3425: "magpie",
}
_LAYA_MODEL_ALIASES = {
    "multilingual": "laya-multilingual-mlx",
    "typed-decisions": "laya-typed-decisions-mlx",
    "english": "laya-typed-decisions-mlx",
}
PROBE_TIMEOUT = 0.5
MAX_RESPONSE_BYTES = 128 * 1024
MAX_MODELS = 8
MODEL_ID = re.compile(r"[\w.-]+(?:/[\w.-]+)?(?::[\w.-]+)?")
KEY_PREFIX = re.compile(r"(?:^|/)(?:sk[-_]|hf_|gh[pousr]_|github_pat_|xox[baprs]-|eyJ)", re.IGNORECASE)
OPAQUE_TOKEN = re.compile(r"[A-Za-z0-9_]{32,}")

def attachment(model: ModelSpec) -> tuple[str, int, str] | None:
    cfg = model.engine_config
    names = {"splash": "Splash", "omlx": "oMLX", "strata": "Strata", "h3capp": "H3cApp", "laya_mlx": "Laya-MLX"}
    if model.engine not in names or cfg.get("managed"):
        return None
    defaults = {"splash": "http://127.0.0.1:8000", "h3capp": "http://127.0.0.1:8420",
                "laya_mlx": "http://127.0.0.1:18088"}
    try:
        url = urlsplit(cfg.get("base_url", defaults.get(model.engine, "")))
        if (url.scheme != "http" or url.hostname not in {"localhost", "127.0.0.1"}
            or url.username is not None or url.password is not None or url.path not in {"", "/"}
            or url.query or url.fragment):
            return None
        port = url.port or 80
    except (AttributeError, TypeError, ValueError):
        return None
    alias = {"splash": cfg.get("remote_model", model.id), "omlx": cfg.get("alias", model.path.name),
             "strata": cfg.get("model_name", model.id)}.get(model.engine, model.id)
    return names[model.engine], port, alias


def probe_targets(models):
    ports, keys = LEGACY_PORTS.copy(), {}
    for model in models:
        target = attachment(model)
        if target is None:
            continue
        name, port, _ = target
        if ports.setdefault(port, name) != name:
            continue
        cfg = model.engine_config
        key = cfg.get("api_key_file")
        if name == "oMLX":
            if not cfg.get("read_api_key", True):
                continue
            key = key or cfg.get("settings_file", "~/.omlx/settings.json")
        if name == "Splash":
            key = key or "~/.omlx/settings.json"
        if name == "H3cApp":
            key = key or "~/Library/Application Support/H3cApp/api-token"
        if key and name in {"Splash", "H3cApp", "oMLX"}:
            keys[port] = Path(key).expanduser()
    return ports, keys


def auth_headers(path: Path | None) -> dict[str, str]:
    if path is None:
        return {}
    try:
        key = path.read_text(encoding="utf-8").strip()
        if key.startswith("{"):
            data = json.loads(key)
            key = data.get("auth", {}).get("api_key") or data.get("api_key")
    except (OSError, ValueError, AttributeError, RuntimeError):
        return {}
    if not isinstance(key, str) or not key or len(key) > 8192 or not all(33 <= ord(ch) <= 126 for ch in key):
        return {}
    return {"Authorization": f"Bearer {key}"}


def _model_id(value: object) -> str | None:
    if (
        isinstance(value, str) and len(value) <= 120
        and MODEL_ID.fullmatch(value) and not KEY_PREFIX.search(value)
        and not OPAQUE_TOKEN.search(value)
        and all(part not in {".", ".."} for part in value.split("/"))
    ):
        return value
    return None


def _active_state(value: object) -> Residency:
    if value is True or value == "loaded":
        return "loaded"
    if value is False or value in ("idle", "unloaded"):
        return "idle"
    return "unknown"


def _append_model(service: ExternalServiceStatus, value: object, loaded=False) -> None:
    model = _model_id(value)
    if model and model not in service.models and len(service.models) < MAX_MODELS:
        service.models.append(model)
    if loaded and model and model not in service.loaded_models and len(service.loaded_models) < MAX_MODELS:
        service.loaded_models.append(model)


def _apply_status(service: ExternalServiceStatus, data: dict) -> None:
    models = data.get("data", data.get("models"))
    summary = models if isinstance(models, dict) else data
    entries = models if isinstance(models, list) else []
    states = []
    for item in entries:
        if not isinstance(item, dict):
            continue
        reported = item.get("status")
        if isinstance(reported, dict):
            reported = reported.get("value")
        states.append(_active_state(item.get("loaded", item.get("is_loaded", reported))))
        _append_model(service, item.get("id"), states[-1] == "loaded")

    # oMLX builds can expose loaded/active models as a list or a count.
    if service.name == "oMLX":
        for key in ("loaded_models", "models_loaded", "active_models", "loaded", "active"):
            value = summary.get(key)
            if type(value) is int and value >= 0:
                states.append("loaded" if value else "idle")
            elif isinstance(value, list):
                states.append("loaded" if value else "idle")
                for item in value:
                    _append_model(service, item.get("id") if isinstance(item, dict) else item, loaded=True)
        if type(data.get("active_requests")) is int and data["active_requests"] > 0:
            states.append("loaded")

    if service.name == "Splash" and isinstance(weights := data.get("weights"), dict):
        if weights.get("released") is True:
            states.append("idle")
        elif (weights.get("released") is False and data.get("ready") is True
              and isinstance(data.get("transport", {}), dict)
              and not data.get("transport", {}).get("status_stale")):
            states.append("loaded")
            service.loaded_models = service.models.copy()
    if service.name == "H3cApp" and data.get("is_generating") is True:
        states.append("loaded")
    if service.name == "Laya-MLX":
        for item in entries:
            if isinstance(item, str):
                _append_model(service, _LAYA_MODEL_ALIASES.get(item, item))
        loaded = data.get("loaded_models")
        if isinstance(loaded, list):
            if loaded:
                states.append("loaded")
                for item in loaded:
                    raw = item.get("id") if isinstance(item, dict) else item
                    _append_model(service, _LAYA_MODEL_ALIASES.get(raw, raw) if isinstance(raw, str) else raw, loaded=True)
            elif data.get("ok") is True or data.get("ready") is True:
                states.append("idle")

    if "loaded" in states:
        service.residency = "loaded"
    elif service.residency != "loaded" and "idle" in states:
        service.residency = "idle"


async def _inspect_http(client: httpx.AsyncClient, service: ExternalServiceStatus, path: str, headers: dict) -> None:
    try:
        async with client.stream("GET", f"http://127.0.0.1:{service.port}{path}", headers=headers) as response:
            if response.status_code in (401, 403):
                service.auth_required = True
                service.residency = "auth_required"
            if not response.is_success:
                return
            body = bytearray()
            async for chunk in response.aiter_bytes():
                if len(body) + len(chunk) > MAX_RESPONSE_BYTES:
                    return
                body.extend(chunk)
        data = json.loads(body)
    except (httpx.RequestError, ValueError, RecursionError):
        return  # Keep the TCP observation. Never forward upstream errors or response bodies.
    if isinstance(data, dict):
        if service.auth_required:
            service.auth_required = False
            service.residency = "unknown"
        _apply_status(service, data)


async def _probe_port(client, port, name, snapshot, key_file) -> ExternalServiceStatus:
    service = ExternalServiceStatus(name, port)
    owner = snapshot.owners.get(port)
    if owner:
        service.pid = owner.pid
        service.process_name = owner.process_name
        service.cmdline_summary = owner.cmdline_summary
        service.footprint_gb = owner.footprint_gb
    if port in snapshot.ambiguous or (owner and owner.name != name):
        service.listening = True
        service.residency = "port_conflict"
        return service
    try:
        async with asyncio.timeout(PROBE_TIMEOUT):
            _, writer = await asyncio.open_connection("127.0.0.1", port)
            service.listening = True
            writer.close()
            await writer.wait_closed()
            if not owner:
                return service
            headers = auth_headers(key_file)
            paths = {"oMLX": ("/api/status", "/v1/models"), "Splash": ("/v1/models", "/status"),
                     "H3cApp": ("/api/status", "/v1/models"),
                     "Laya-MLX": ("/status", "/v1/models")}.get(name, ("/v1/models", "/api/status"))
            for path in paths:
                await _inspect_http(client, service, path, headers)
                if ((service.auth_required and not headers) or service.loaded_models
                        or (name == "Laya-MLX" and service.residency in {"loaded", "idle"})):
                    break
    except (OSError, TimeoutError):
        return service
    return service


def service_category(service, configured):
    if service.residency == "port_conflict":
        return "conflict"
    permanent = {("magpie", 3425), ("Splash", 8000), ("Laya-MLX", 18088),
                 *(("Strata", p) for p in (18084, 18085, 18086))}
    if service.pid and (service.name, service.port) in permanent | configured:
        return "cooperative"
    return "unmanaged"


async def probe_external_engines(
    managed_ports: Collection[int] = (), *, snapshot: ProcessSnapshot | None = None, models=(),
) -> list[ExternalServiceStatus]:
    targets, keys = probe_targets(models)
    if snapshot is None:
        snapshot = await asyncio.to_thread(process_snapshot, targets)
    ports = [(port, name) for port, name in targets.items()
             if port not in managed_ports and port not in snapshot.managed_ports]
    if not ports:
        return []
    async with httpx.AsyncClient(trust_env=False, timeout=PROBE_TIMEOUT) as client:
        services = await asyncio.gather(*(_probe_port(client, port, name, snapshot, keys.get(port)) for port, name in ports))
    configured = {a[:2] for model in models if (a := attachment(model))}
    for service in services:
        service.category = service_category(service, configured)
    return services
