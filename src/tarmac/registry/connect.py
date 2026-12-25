"""Preview client settings and explicitly register Tarmac in Pi's local configuration."""

import fcntl
import json
import os
import shlex
import tempfile
from dataclasses import dataclass
from datetime import UTC, datetime
from enum import StrEnum
from pathlib import Path

from tarmac.config import load_tarmac_config
from tarmac.core.parameters import (
    OPENAI_BASE_URL,
    chat_models,
    client_model_capabilities,
)
from tarmac.models import ModelCatalog
from tarmac.registry.branding import published
from tarmac.registry.consistency import check_pi_models_consistency

MCP_COMMAND = "~/.local/bin/tarmac-mcp"
PI_MCP_ADD = f"pi mcp add tarmac -- {MCP_COMMAND}"


class ConnectTarget(StrEnum):
    PI = "pi"
    CODEX = "codex"
    OPENCODE = "opencode"
    GENERIC = "generic"
    CURSOR = "cursor"
    CLAUDE = "claude"
    HARNESS = "harness"


class ConnectError(RuntimeError):
    pass


@dataclass
class PiConnection:
    pi_mcp_connected: bool
    pi_models_connected: bool
    openai_base_url: str = OPENAI_BASE_URL
    mcp_command: str = MCP_COMMAND


@dataclass
class PiApplyResult:
    backup_dir: Path | None
    rollback_commands: list[str]


def _json(data: dict) -> str:
    return json.dumps(data, indent=2, ensure_ascii=False, allow_nan=False)


def _pi_paths(home: Path) -> dict[str, Path]:
    agent_dir = home / ".pi" / "agent"
    return {"providers": agent_dir / "models.json", "mcpServers": agent_dir / "mcp.json"}


def _read_config(path: Path) -> bytes | None:
    try:
        return path.read_bytes()
    except FileNotFoundError:
        return None
    except OSError:
        raise ConnectError(f"Could not read Pi config {path}.") from None


def _parse_config(path: Path, section: str, raw: bytes | None) -> dict:
    try:
        data = {} if raw is None else json.loads(raw)
    except ValueError:
        raise ConnectError(f"Invalid JSON in Pi config {path}.") from None
    if not isinstance(data, dict) or not isinstance(data.get(section, {}), dict):
        raise ConnectError(f"Expected an object with a {section} object in Pi config {path}.")
    return data


def inspect_pi(home: Path) -> PiConnection:
    def registered(section: str, path: Path) -> bool:
        try:
            # Query only the registration name. Credentials and entry values never leave the parser.
            return "tarmac" in _parse_config(path, section, _read_config(path)).get(section, {})
        except ConnectError:
            return False

    paths = _pi_paths(home)
    return PiConnection(
        pi_mcp_connected=registered("mcpServers", paths["mcpServers"]),
        pi_models_connected=registered("providers", paths["providers"]),
    )


def _pi_entries(catalog: ModelCatalog) -> dict[str, dict]:
    models = []
    display = published(catalog, load_tarmac_config())
    for model in chat_models(catalog):
        capabilities = client_model_capabilities(model)
        models.append({
            "id": model.id,
            "name": display[model.id],
            **capabilities,
        })
    return {
        "providers": {
            "api": "openai-completions", "baseUrl": OPENAI_BASE_URL,
            "apiKey": "tarmac-local", "headers": {"X-Tarmac-Catalog": "2"}, "models": models,
        },
        "mcpServers": {"command": MCP_COMMAND},
    }


def preview_connection(target: ConnectTarget, catalog: ModelCatalog, home: Path) -> str:
    if target == ConnectTarget.PI:
        state = inspect_pi(home)
        entries = _pi_entries(catalog)
        return "\n".join([
            f'Pi MCP registration: {"present" if state.pi_mcp_connected else "absent"}',
            f'Pi model provider: {"present" if state.pi_models_connected else "absent"}',
            "~/.pi/agent/models.json", _json({"providers": {"tarmac": entries["providers"]}}),
            "~/.pi/agent/mcp.json", _json({"mcpServers": {"tarmac": entries["mcpServers"]}}),
            PI_MCP_ADD, "Verify registration: pi mcp list",
        ])

    command = str(home / ".local/bin/tarmac-mcp")
    if target == ConnectTarget.CODEX:
        return "\n".join([
            "~/.codex/config.toml",
            "[mcp_servers.tarmac]", f"command = {json.dumps(command, ensure_ascii=False)}",
            "",
            "Use MCP in Codex. Its native model provider requires the Responses API.",
            f'For Chat Completions clients, base_url = "{OPENAI_BASE_URL}".',
        ])
    if target == ConnectTarget.OPENCODE:
        display = published(catalog, load_tarmac_config())
        return "\n".join([
            "opencode.json",
            _json({
                "mcp": {"tarmac": {"type": "local", "command": [command], "enabled": True}},
                "provider": {"tarmac": {
                    "npm": "@ai-sdk/openai-compatible", "name": "Tarmac",
                    "options": {"baseURL": OPENAI_BASE_URL},
                    "models": {model.id: {"name": display[model.id]} for model in chat_models(catalog)},
                }},
            }),
        ])
    return _json({
        "mcpServers": {"tarmac": {"command": MCP_COMMAND}},
        "base_url": OPENAI_BASE_URL, "api_key": "tarmac-local",
    })


def _atomic_write(path: Path, data: bytes) -> None:
    with tempfile.NamedTemporaryFile(dir=path.parent, prefix=f".{path.name}.", delete=False) as temp:
        staged = Path(temp.name)
        try:
            temp.write(data)
            temp.flush()
            os.fsync(temp.fileno())
            temp.close()
            staged.replace(path)
        finally:
            staged.unlink(missing_ok=True)


def _check_unchanged(path: Path, original: bytes | None) -> None:
    if path.is_symlink() or _read_config(path) != original:
        raise ConnectError(f"Pi config changed during apply: {path}.")


def _apply_locked(home: Path, catalog: ModelCatalog, backup_root: Path, *, sync_models: bool = False) -> PiApplyResult:
    paths = _pi_paths(home)
    original, changes = {}, {}
    targeted_providers = False
    for section, entry in _pi_entries(catalog).items():
        if sync_models and section != "providers":
            continue
        path = paths[section]
        if path.is_symlink() or (path.exists() and not path.is_file()):
            raise ConnectError(f"Expected a regular Pi config file at {path}.")
        original[path] = _read_config(path)
        config = _parse_config(path, section, original[path])
        entries = config.setdefault(section, {})
        if sync_models:
            existing = entries.get("tarmac")
            if not isinstance(existing, dict) or existing.get("baseUrl") != OPENAI_BASE_URL:
                continue
            targeted_providers = True
            headers = existing.get("headers", {})
            if not isinstance(headers, dict):
                raise ConnectError(f"Expected a headers object for Tarmac in {path}.")
            # Automatic startup reconciliation retains the user's current display names.
            existing_models = existing.get("models")
            if not isinstance(existing_models, list):
                existing_models = []
            previous = {m.get("id"): m.get("name") for m in existing_models if isinstance(m, dict)}
            discovered = {m.id for m in catalog.models if m.source}
            entry["models"] = [row for row in entry["models"] if row["id"] in previous or row["id"] not in discovered]
            for row in entry["models"]:
                if isinstance(previous.get(row["id"]), str):
                    row["name"] = previous[row["id"]]
            entry = existing | {"models": entry["models"], "headers": headers | entry["headers"]}
        elif section == "providers":
            targeted_providers = True
        if entries.get("tarmac") != entry:
            entries["tarmac"] = entry
            changes[path] = f"{_json(config)}\n".encode()
    if not changes:
        if targeted_providers:
            report = check_pi_models_consistency(
                home, catalog, require_registered=not sync_models, include_discovered=not sync_models,
            )
            if report.registered and not report.consistent:
                summary = "; ".join(d.message for d in report.drifts[:5])
                raise ConnectError(f"Pi model consistency check failed: {summary}")
        return PiApplyResult(None, [])

    timestamp = datetime.now(UTC).strftime("%Y%m%dT%H%M%S.%fZ")
    backup_dir = backup_root / timestamp
    backup_dir.mkdir(mode=0o700)
    for path, raw in original.items():
        if raw is not None:
            _atomic_write(backup_dir / path.name, raw)

    written = []
    rollback = []
    try:
        for path, payload in changes.items():
            path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            _check_unchanged(path, original[path])
            _atomic_write(path, payload)
            written.append(path)
            dest = shlex.quote(str(path))
            rollback.append(
                f"rm -- {dest}" if original[path] is None
                else f"cp -- {shlex.quote(str(backup_dir / path.name))} {dest}"
            )
        if paths["providers"] in written:
            report = check_pi_models_consistency(
                home, catalog, require_registered=True, include_discovered=not sync_models,
            )
            if not report.consistent:
                summary = "; ".join(d.message for d in report.drifts[:5])
                raise ConnectError(f"Post-sync Pi model consistency check failed: {summary}")
    except (ConnectError, OSError) as exc:
        for path in reversed(written):
            try:
                _check_unchanged(path, changes[path])
                if original[path] is None:
                    path.unlink()
                else:
                    _atomic_write(path, original[path])
            except (ConnectError, OSError):
                instructions = "\n".join(rollback)
                raise ConnectError(
                    f"Could not finish Pi registration or safely restore {path}. Backups: {backup_dir}\n"
                    f"Review these rollback commands before use:\n{instructions}"
                ) from None
        detail = str(exc) if isinstance(exc, ConnectError) else f"Could not update Pi config {path}."
        raise ConnectError(f"{detail} Backups: {backup_dir}") from None
    return PiApplyResult(backup_dir, rollback)


def apply_pi_connection(home: Path, catalog: ModelCatalog, *, sync_models: bool = False) -> PiApplyResult:
    backup_root = home / "Library" / "Application Support" / "Tarmac" / "connect-backups"
    try:
        backup_root.mkdir(mode=0o700, parents=True, exist_ok=True)
        fd = os.open(backup_root / ".lock", os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
        with os.fdopen(fd, "rb") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            return _apply_locked(home, catalog, backup_root, sync_models=sync_models)
    except (OSError, ValueError) as exc:
        if isinstance(exc, ValueError):
            raise ConnectError("Pi config contains values that could not be preserved as JSON.") from None
        raise ConnectError(f"Could not prepare Pi config backups in {backup_root}.") from None
