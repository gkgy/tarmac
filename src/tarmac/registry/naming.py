"""Preview and publish model labels without changing client routing parameters."""
import hashlib
import json
from pathlib import Path

import yaml

from tarmac.registry import branding
from tarmac.registry.connect import OPENAI_BASE_URL, ConnectError, _atomic_write

FIELDS = ("branding_style", "badge_style", "verbosity", "custom_aliases")


def client_files(home):
    return {"pi": home / ".pi/agent/models.json", "harness": home / ".dsh/profiles/desktop/cordis.patch.yml",
            "opencode": home / ".config/opencode/opencode.json"}


def harness_labels(raw, display, previous_names):
    # Edit individual YAML scalar ranges to retain comments, layout, plugins and credentials.
    def mapping(node):
        return {k.value: v for k, v in node.value} if isinstance(node, yaml.MappingNode) else {}
    root = yaml.compose(raw)
    if not isinstance(root, yaml.SequenceNode):
        return None
    for plugin in root.value:
        node = mapping(plugin)
        if getattr(node.get("id"), "value", "") != "llm-pi-ai":
            continue
        providers = mapping(mapping(node.get("config")).get("providers"))
        provider = mapping(providers.get("tarmac"))
        if getattr(provider.get("baseURL"), "value", "") != OPENAI_BASE_URL:
            continue
        edits = []
        def change(node, value, edits=edits):
            if isinstance(node, yaml.ScalarNode) and node.value != value:
                edits.append((node.start_mark.index, node.end_mark.index, json.dumps(value, ensure_ascii=False)))
        change(provider.get("displayName"), "✈ Tarmac 本地算力底座")
        for row in getattr(provider.get("models"), "value", ()):
            fields = mapping(row)
            key = getattr(fields.get("id"), "value", "")
            if key in display:
                previous_names[getattr(fields.get("name"), "value", "")] = key
                change(fields.get("name"), display[key])
        text = raw.decode()
        for start, end, value in sorted(edits, reverse=True):
            text = text[:start] + value + text[end:]
        yaml.safe_load(text)
        return text.encode()
    return None


def client_labels(home, display, previous_names):
    changes = {}
    for name, path in client_files(home).items():
        if not path.is_file():
            continue
        raw = path.read_bytes()
        if name == "harness":
            new = harness_labels(raw, display, previous_names)
        else:
            doc = json.loads(raw)
            section = "providers" if name == "pi" else "provider"
            provider = doc.get(section, {}).get("tarmac") or {}
            if (provider.get("baseUrl") or provider.get("options", {}).get("baseURL")) != OPENAI_BASE_URL:
                continue
            if name == "pi":
                for row in provider.get("models", []):
                    if row.get("id") in display:
                        previous_names[row.get("name", "")] = row["id"]
                        row["name"] = display[row["id"]]
            else:
                provider["name"] = "✈ Tarmac 本地算力底座"
                for key, row in provider.get("models", {}).items():
                    if key in display:
                        previous_names[row.get("name", "")] = key
                        row["name"] = display[key]
            new = raw if json.loads(raw) == doc else (json.dumps(doc, ensure_ascii=False, indent=2) + "\n").encode()
        if new is not None:
            changes[name] = (path, raw, new)
    return changes


def settings(config):
    return {k: getattr(config, k) for k in FIELDS}


def configure(catalog, config, directory, body):
    path = directory / "tarmac.yaml"
    original = path.read_bytes() if path.exists() else None
    raw = yaml.safe_load(original) if original else config.model_dump(mode="json")
    previous = settings(config)
    proposed = previous.copy()
    journal = directory / "naming-rollback.json"
    undo = None
    if body.rollback:
        if not journal.is_file():
            raise ConnectError("No naming change to roll back")
        undo = json.loads(journal.read_bytes())
        if undo["after"] != previous:
            raise ConnectError("Naming settings changed since the last sync")
        proposed.update(undo["before"])
    else:
        if body.badge_style is not None:
            proposed["badge_style"] = body.badge_style
            proposed["branding_style"] = {"prefix_full": "prefix", "plane_icon": "prefix"}.get(body.badge_style, body.badge_style)
        if body.verbosity is not None:
            proposed["verbosity"] = body.verbosity
        if body.model_id is not None:
            if body.model_id not in {m.id for m in catalog.models}:
                raise ValueError("Unknown model")
            overrides = dict(config.custom_aliases)
            if body.custom_alias:
                overrides[body.model_id] = body.custom_alias.strip()
            else:
                overrides.pop(body.model_id, None)
            proposed["custom_aliases"] = overrides
    updated = config.model_copy(update=proposed)
    display = branding.published(catalog, updated)
    old_aliases = branding.aliases(catalog, config)
    history = dict(config.naming_history)
    if body.model_id and body.custom_alias:
        alias = body.custom_alias.strip()
        if not alias or not alias.isprintable() or (alias in old_aliases and old_aliases[alias].id != body.model_id):
            raise ValueError("Custom alias is empty, reserved, or already used")
    for key, value in display.items():
        if value in old_aliases and old_aliases[value].id != key:
            raise ValueError(f"Display name already routes to another model: {value}")
    # Retain all old custom variants after subsequent edits and process restarts.
    if proposed != previous:
        history.update({a: m.id for a, m in old_aliases.items() if a != m.id})
    client_names = {}
    changes = client_labels(Path.home(), display, client_names) if body.sync or undo or body.dry_run else {}
    if body.sync and not undo:
        for old, key in client_names.items():
            if old and (old not in old_aliases or old_aliases[old].id == key):
                history[old] = key
    if undo:
        for name, record in undo["clients"].items():
            if name not in changes or hashlib.sha256(changes[name][1]).hexdigest() != record["sha256"]:
                raise ConnectError(f"{name} configuration changed since synchronization")
        changes = {n: (p, old, undo["clients"][n]["original"].encode()) for n, (p, old, _) in changes.items()
                   if n in undo["clients"]}
    answer = {"badge_style": proposed["badge_style"] or ("prefix_full" if proposed["branding_style"] == "prefix" else proposed["branding_style"]),
              "verbosity": proposed["verbosity"], "custom_aliases": proposed["custom_aliases"],
              "models": display, "clients": list(changes), "dry_run": body.dry_run}
    if body.dry_run:
        return answer
    pending = [(p, old, new) for p, old, new in changes.values() if old != new]
    payload = yaml.safe_dump(raw | proposed | {"naming_history": history}, sort_keys=False, allow_unicode=True).encode()
    pending.append((path, original, payload))
    # Store rollback bytes privately in the same user config directory. The API only returns names.
    record = {"before": previous, "after": proposed, "clients": {
        n: {"original": old.decode(), "sha256": hashlib.sha256(new).hexdigest()}
        for n, (_, old, new) in changes.items() if old != new}}
    if not undo and (proposed != previous or any(old != new for _, old, new in changes.values())):
        pending.append((journal, journal.read_bytes() if journal.exists() else None, json.dumps(record).encode()))
    written = []
    try:
        for dest, before, after in pending:
            if dest.is_symlink() or (dest.read_bytes() if dest.exists() else None) != before:
                raise ConnectError(f"Concurrent edit detected in {dest}")
            _atomic_write(dest, after)
            written.append((dest, before, after))
        if undo:
            journal.unlink()
    except (OSError, ConnectError):
        for dest, before, after in reversed(written):
            if dest.read_bytes() == after:
                if before is None:
                    dest.unlink()
                else:
                    _atomic_write(dest, before)
        raise
    for key, val in proposed.items():
        setattr(config, key, val)
    config.naming_history = history
    return answer

