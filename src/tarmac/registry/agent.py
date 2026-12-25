import fcntl
import json
import re
import shutil
import tomllib
from contextlib import contextmanager
from pathlib import Path
from tempfile import NamedTemporaryFile

import yaml

from tarmac.config import load_tarmac_config
from tarmac.registry.branding import published
from tarmac.registry.connect import (
    ConnectError,
    _atomic_write,
    _pi_entries,
    apply_pi_connection,
)

TOOLS = ["tarmac_status", "tarmac_scan_models", "tarmac_onboard_models", "tarmac_list_models",
         "tarmac_configure_naming", "tarmac_set_model_policy", "tarmac_manage_runway", "tarmac_connect_agent"]
CLIENTS = {"pi": ".pi/agent", "codex": ".codex", "claude": ".claude", "cursor": ".cursor",
           "opencode": ".config/opencode", "generic": ".tarmac", "harness": ".dsh/profiles/desktop"}
SKILL = Path(__file__).resolve().parents[1] / "skills/tarmac/SKILL.md"


def export_skill(directory):
    dest = Path(directory).expanduser() / "SKILL.md"
    dest.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    if dest.exists() and dest.read_bytes() != SKILL.read_bytes() and not dest.read_text().startswith("---\nname: tarmac\n"):
        raise ConnectError(f"Another skill exists at {dest}")
    _atomic_write(dest, SKILL.read_bytes())
    return dest


@contextmanager
def mcp_session():
    root = Path.home() / "Library/Application Support/Tarmac/mcp-sessions"
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    with NamedTemporaryFile(dir=root) as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        yield


def mcp_connections():
    count = 0
    for path in (Path.home() / "Library/Application Support/Tarmac/mcp-sessions").glob("tmp*"):
        try:
            with path.open("rb") as lock:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            count += 1
        except FileNotFoundError:
            continue
    return count


def clients(home):
    return [{"id": key, "detected": (home / folder).is_dir() or bool(shutil.which(key))}
            for key, folder in CLIENTS.items()]


def connect_agent(target, catalog, apply=False, home=None):
    home = home or Path.home()
    if target not in CLIENTS:
        raise ValueError("Unknown agent client")
    display = published(catalog, load_tarmac_config())
    root = home / CLIENTS[target]
    executable = str(home / ".local/bin/tarmac")
    entry = {"command": executable, "args": ["mcp"]}
    doc = {"mcpServers": {"tarmac": entry}}
    path = root / "mcp.json"
    skill = root / "skills/tarmac"
    if target == "codex":
        path = root / "config.toml"
        doc = "[mcp_servers.tarmac]\ncommand = " + json.dumps(executable) + '\nargs = ["mcp"]\n'
    elif target == "claude":
        path = home / ".claude.json"
    elif target == "opencode":
        path = root / "opencode.json"
        doc = {"mcp": {"tarmac": {"type": "local", "command": [executable, "mcp"], "enabled": True}},
               "provider": {"tarmac": {"npm": "@ai-sdk/openai-compatible", "name": "Tarmac",
               "options": {"baseURL": "http://127.0.0.1:19000/v1"}, "models": {
                   m.id: {"name": display[m.id]} for m in catalog.models if m.modality in {"llm", "vlm"}}}}}
    elif target == "harness":
        path = root / "cordis.patch.yml"
        doc = {"displayName": "✈ Tarmac 本地算力底座", "api": "openai-completions",
               "baseURL": "http://127.0.0.1:19000/v1", "models": _pi_entries(catalog)["providers"]["models"]}
    elif target == "pi":
        doc["providers"] = {"tarmac": _pi_entries(catalog)["providers"]}
    result = {"target": target, "path": str(path), "skill": str(skill / "SKILL.md"),
              "snippet": doc, "applied": False, "models": display, "provider": "✈ Tarmac 本地算力底座", "catalog": "http://127.0.0.1:19000/v1/models"}
    if not apply:
        return result
    root.mkdir(parents=True, exist_ok=True)
    with (root / ".tarmac-connect.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        if target == "pi":
            apply_pi_connection(home, catalog)
        else:
            old = path.read_text() if path.exists() else ""
            if target == "harness":
                plugins = yaml.safe_load(old) if old else []
                if not isinstance(plugins, list):
                    raise ConnectError(f"Expected a Cordis plugin list in {path}")
                plugin = next((p for p in plugins if isinstance(p, dict) and p.get("id") == "llm-pi-ai"), None)
                if plugin is None:
                    plugin = {"id": "llm-pi-ai", "name": "@deepseek-ai/dsh-llm-pi-ai"}
                    plugins.append(plugin)
                providers = plugin.setdefault("config", {}).setdefault("providers", {})
                providers["tarmac"] = providers.get("tarmac", {}) | doc
                new = yaml.safe_dump(plugins, allow_unicode=True, sort_keys=False)
            elif target == "codex":
                data = tomllib.loads(old)
                if data.get("mcp_servers", {}).get("tarmac") == entry:
                    new = old
                else:
                    clean = re.sub(r"(?ms)^\[mcp_servers\.tarmac\][^\n]*\n.*?(?=^\[|\Z)", "", old)
                    new = clean.rstrip() + "\n\n" + doc
                    if tomllib.loads(new)["mcp_servers"]["tarmac"] != entry:
                        raise ConnectError(f"Could not safely merge {path}")
            else:
                data = json.loads(old) if old else {}
                for section, entries in doc.items():
                    if not isinstance(data, dict) or not isinstance(data.get(section, {}), dict):
                        raise ConnectError(f"Invalid {section} in {path}")
                    data.setdefault(section, {}).update(entries)
                new = json.dumps(data, ensure_ascii=False, indent=2) + "\n"
            if new != old:
                if old:
                    _atomic_write(path.with_suffix(path.suffix + ".tarmac-backup"), old.encode())
                _atomic_write(path, new.encode())
        export_skill(skill)
    return result | {"applied": True}

