"""Read-only inventory and opt-in instructions for existing macOS LaunchAgents."""

import re
import shlex
from collections import Counter
from dataclasses import dataclass
from pathlib import Path
from tempfile import NamedTemporaryFile
from urllib.parse import urlsplit

from tarmac.models import ModelCatalog
from tarmac.registry.scanner import Service, scan_services

TITLE = "# Tarmac legacy LaunchAgent migration plan"
BACKUPS = Path("Library/Application Support/Tarmac/migration-backups")
KNOWN_SPLASH_PORT = 8000


@dataclass
class MigrationEntry:
    service: Service
    target: str
    ports: list[int]
    notes: list[str]


def _target(label: str) -> tuple[str, str | None]:
    label = re.sub(r"[_.-]+", "-", label.casefold())
    if "model-night-rest" in label:
        return "night_rest", None
    if "pi-local-switch" in label or "model-switch" in label:
        return "gateway", None
    if "splash" in label:
        target = "splash-qwen3.8-27b-q8" if "qwen-uncensored" in label or "27b" in label else None
        return "splash", target
    if "strata" in label:
        is_sq20 = re.search(r"(?:^|-)sq-?20$", label)
        return "strata", "inkling-2-mini-strata" if is_sq20 and "inkling" in label else None
    if "omlx" in label:
        return "omlx", "qwen3.6-35b-mlx" if "35b" in label else None
    if "inkling2-mini" in label or "inkling-2-mini" in label:
        return "llama_cpp", "inkling-2-mini-gguf"
    return "", None


def plan_migration(home: Path, catalog: ModelCatalog, gateway_port: int) -> list[MigrationEntry]:
    specs = {spec.id: spec for spec in catalog.models}
    entries = []
    for service in scan_services(home / "Library/LaunchAgents"):
        engine, model_id = _target(service.label)
        if not engine:
            engine, model_id = _target(service.path.stem)
        if not engine:
            continue

        ports = service.ports.copy()
        if not ports and engine == "splash":
            ports.append(KNOWN_SPLASH_PORT)
        model = specs.get(model_id)
        notes = []
        if not service.ports and ports:
            notes.append("Port is inferred from the installed Splash convention. Verify the listener before migrating.")
        if model is not None and model.engine == engine:
            target = f"{model.id} ({engine})"
            config = model.engine_config
            origin = config.get("base_url")
            attached = bool(origin) and not config.get("managed")
            if attached:
                attach_port = urlsplit(origin).port
                notes.append(f"Catalog attaches to port {attach_port or 'default'}; keep its backing service running.")
                if attach_port not in ports:
                    notes.append("Verify the catalog attachment matches this LaunchAgent.")
            else:
                notes.append(f"Running both may duplicate model residency ({model.est_ram_gb:g} GiB catalog estimate).")
        elif engine == "gateway":
            target = "Tarmac gateway / model catalog"
            notes.append("Update and verify every client before stopping the proxy.")
        elif engine == "night_rest":
            target = "Scheduler idle TTL / night_rest configuration"
            notes.append("Idle eviction is available; a scheduled night-rest replacement needs verification.")
        else:
            target = f"{engine} (catalog entry needs verification)"
            notes.append("Check the exact weights and configuration before switching; parallel models can consume additional memory.")
        entries.append(MigrationEntry(service, target, ports, notes))

    counts = Counter(port for entry in entries for port in entry.ports)
    for entry in entries:
        for port in entry.ports:
            if port == gateway_port:
                entry.notes.append(f"Port {port} conflicts with the Tarmac gateway.")
            if 19100 <= port <= 19199:
                entry.notes.append(f"Port {port} overlaps Tarmac's managed port range.")
            if counts[port] > 1:
                entry.notes.append(f"Port {port} is listed by multiple legacy agents.")
    return entries


def render_migration_markdown(entries: list[MigrationEntry], home: Path) -> str:
    def cell(text: str) -> str:
        return text.replace("|", "&#124;").replace("\n", " ").replace("\r", " ")

    lines = [
        TITLE, "",
        (
            "This report records the LaunchAgent configuration found at scan time. "
            "Check the current listeners before making changes."
        ), "",
        "| LaunchAgent | Ports | Tarmac target | Notes |",
        "| --- | --- | --- | --- |",
    ]
    for entry in entries:
        label = cell(entry.service.label)
        ports = ", ".join(map(str, entry.ports)) or "Undeclared"
        lines.append(f"| {label} | {ports} | {cell(entry.target)} | {cell(' '.join(entry.notes))} |")
    if entries:
        backup_root = shlex.quote(str(home / BACKUPS))
        lines.extend([
            "", "## Optional manual cutover", "",
            (
                "After the owner approves an individual service, validate its replacement, repoint clients and prepare "
                "the backup directory. For an attached service, keep it running while Tarmac depends on it."
            ), "",
            "```sh",
            f'install -d -m 700 {backup_root} && backup_dir="$(mktemp -d {backup_root}/launchagents.XXXXXX)"',
            "```",
        ])
    for entry in entries:
        path = shlex.quote(str(entry.service.path))
        name = shlex.quote(entry.service.path.name)
        lines.extend([
            "", f"### {cell(entry.service.label)}", "", "```sh",
            (
                f'test -n "$backup_dir" && test -d "$backup_dir" && '
                f'cp -p {path} "$backup_dir"/{name} && launchctl bootout "gui/$(id -u)" {path}'
            ),
            "```", "", "To roll back while the original plist is still installed, run the following.", "",
            "```sh", f'launchctl bootstrap "gui/$(id -u)" {path}', "```",
        ])
    return "\n".join(lines) + "\n"


def write_migration_guide(
    output: Path, contents: str, home: Path, *, protected_roots: tuple[Path, ...] = (),
) -> None:
    output = output.expanduser()
    roots = (home / "Library/LaunchAgents", *protected_roots)
    resolved = output.resolve()
    if output.suffix.lower() != ".md" or output.is_symlink() or any(
        resolved.is_relative_to(root.resolve()) for root in roots
    ):
        raise ValueError("Migration guide must be a Markdown file outside protected directories")
    if resolved.exists():
        with resolved.open(encoding="utf-8") as stream:
            if stream.readline(len(TITLE) + 2).strip() != TITLE:
                raise ValueError(f"Migration guide would overwrite an unrelated file: {resolved}")
    resolved.parent.mkdir(parents=True, exist_ok=True)
    with NamedTemporaryFile(mode="w", dir=resolved.parent, encoding="utf-8", delete=False) as stream:
        temp = Path(stream.name)
        try:
            stream.write(contents)
            stream.close()
            temp.replace(resolved)
        finally:
            temp.unlink(missing_ok=True)
