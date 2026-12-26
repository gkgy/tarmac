import asyncio
import json
import os
import sys
from contextvars import ContextVar
from pathlib import Path
from typing import Annotated
from urllib.parse import quote, unquote, urlsplit

import httpx
import typer
import uvicorn
from rich import box
from rich.console import Console
from rich.table import Table
from rich.text import Text

from tarmac.adapters.mock import mock_registry
from tarmac.adapters.registry import build_default_adapters
from tarmac.config import load_model_catalog, load_tarmac_config, resolve_tarmac_home
from tarmac.core.launcher import (
    LauncherError,
    dashboard_url,
    install_launcher,
    open_dashboard,
    stop_daemon,
    uninstall_launcher,
)
from tarmac.core.memory import probe_memory
from tarmac.core.scheduler import MemoryLeaseScheduler
from tarmac.core.upgrades import (
    UpgradeError,
    UpgradePlan,
    apply_upgrade,
    plan_upgrades,
    run_doctor,
)
from tarmac.core.volume import VolumeGuard, VolumeUnavailableError
from tarmac.gateway.app import _loopback, create_app
from tarmac.models import InvokeRequest, Modality
from tarmac.registry.agent import connect_agent, export_skill
from tarmac.registry.connect import (
    ConnectError,
    ConnectTarget,
    _atomic_write,
    apply_pi_connection,
    preview_connection,
)
from tarmac.registry.consistency import (
    DEFAULT_APP_PATH,
    ReleaseSnapshot,
    capture_release_snapshot,
    check_pi_models_consistency,
    compare_release_snapshots,
)
from tarmac.registry.migrate import (
    plan_migration,
    render_migration_markdown,
    write_migration_guide,
)
from tarmac.registry.onboard import discover
from tarmac.registry.scaffold import scaffold_adapter
from tarmac.registry.scanner import render_audit_markdown, scan_assets

app = typer.Typer(no_args_is_help=True)
console = Console()
_json_mode = ContextVar("tarmac_json", default=False)
scaffold_app = typer.Typer(no_args_is_help=True)
app.add_typer(scaffold_app, name="scaffold")
snapshot_app = typer.Typer(no_args_is_help=True)
app.add_typer(snapshot_app, name="snapshot")


def _daemon_url(url: str | None) -> str:
    url = url or os.environ.get("TARMAC_BASE_URL")
    if url is None:
        url = dashboard_url(load_tarmac_config().server)
    return url.rstrip("/")


def _fail(message: str) -> None:
    typer.echo(message, err=True)
    raise typer.Exit(1)


@app.callback(invoke_without_command=True)
def options(ctx: typer.Context, version: bool = typer.Option(False, "--version", is_eager=True),
            structured: bool = typer.Option(False, "--json")):
    if version:
        typer.echo("0.7.7")
        raise typer.Exit()
    token = _json_mode.set(structured)
    ctx.call_on_close(lambda: _json_mode.reset(token))


def structured(flag):
    return flag or _json_mode.get()


def output(data):
    typer.echo(json.dumps(data, ensure_ascii=False, allow_nan=False))


def daemon(method, path, body=None):
    with httpx.Client(trust_env=False, timeout=180) as client:
        try:
            res = client.request(method, _daemon_url(None) + path, json=body)
            res.raise_for_status()
        except httpx.HTTPStatusError as exc:
            _fail(f"Tarmac HTTP {exc.response.status_code}: {exc.response.text}")
        except httpx.RequestError as exc:
            _fail(f"Local gateway unavailable: {exc}")
        return res.json()


@app.command()
def mcp(direct: bool = False):
    """Start the stdio MCP server."""
    from tarmac.mcp.server import build_server
    build_server(direct=direct).run(transport="stdio")


@app.command()
def skill(export: Annotated[Path, typer.Option("--export")]):
    typer.echo(str(export_skill(export)))


@app.command()
def onboard(source: Annotated[list[str] | None, typer.Option()] = None, extra_path: Annotated[list[str] | None, typer.Option()] = None,
            ids: Annotated[list[str] | None, typer.Option("--id")] = None, mode: str = "merge", dry_run: bool = False,
            json_output: bool = typer.Option(False, "--json")):
    """Scan and register selected candidates in the running gateway."""
    output(daemon("POST", "/api/onboard/apply", {"sources": source or None, "extra_paths": extra_path,
           "ids": ids or None, "mode": mode, "dry_run": dry_run}))


@app.command()
def naming(badge_style: str | None = None, verbosity: str | None = None, model_id: str | None = None,
           custom_alias: str | None = None, sync: bool = False, apply: bool = False, rollback: bool = False,
           json_output: bool = typer.Option(False, "--json")):
    """Preview external labels. Use --apply --sync to publish, or --rollback --apply to restore."""
    output(daemon("POST", "/api/naming", {"badge_style": badge_style, "verbosity": verbosity,
        "model_id": model_id, "custom_alias": custom_alias, "sync": sync, "dry_run": not apply, "rollback": rollback}))


@app.command()
def policy(model_id: str | None = None, policy: str | None = None, soft_budget_gb: float | None = None,
           hard_budget_gb: float | None = None, json_output: bool = typer.Option(False, "--json")):
    output(daemon("POST", "/api/onboard/policy", {"model_id": model_id, "policy": policy,
           "soft_budget_gb": soft_budget_gb, "hard_budget_gb": hard_budget_gb}))


@app.command()
def scan(write_report: Path | None = None, dry_run: bool = False, source: Annotated[list[str] | None, typer.Option()] = None,
         extra_path: Annotated[list[str] | None, typer.Option()] = None, json_output: bool = typer.Option(False, "--json")) -> None:
    """Scan locally installed AI assets and LaunchAgent configuration."""
    config = load_tarmac_config()
    if structured(json_output) or source or extra_path:
        output(discover(sources=source or None, extra_paths=extra_path or [], memory=config.memory))
        return
    mounted = VolumeGuard(config.storage).status().mounted
    report = render_audit_markdown(scan_assets(config.storage.external_root, external_mounted=mounted))
    if write_report is not None and not dry_run:
        write_report.parent.mkdir(parents=True, exist_ok=True)
        write_report.write_text(report, encoding="utf-8")
        typer.echo(f"Report written to {write_report}")
    else:
        typer.echo(report, nl=False)


@app.command()
def migrate(write_guide: Path | None = None) -> None:
    """Inspect legacy LaunchAgents and prepare an optional manual migration guide."""
    config = load_tarmac_config()
    home = Path.home()
    entries = plan_migration(home, load_model_catalog(), config.server.port)
    table = Table(title="Legacy LaunchAgent migration plan")
    table.add_column("LaunchAgent", overflow="fold")
    for name in ("Ports", "Tarmac target", "Notes"):
        table.add_column(name)
    for entry in entries:
        table.add_row(
            Text(entry.service.label), ", ".join(map(str, entry.ports)) or "Undeclared",
            Text(entry.target), Text(" ".join(entry.notes)),
        )
    console.print(table)
    if write_guide is not None:
        try:
            write_migration_guide(
                write_guide, render_migration_markdown(entries, home), home,
                protected_roots=(config.storage.models_root,),
            )
        except (OSError, ValueError) as exc:
            _fail(str(exc))
        typer.echo(f"Guide written to {write_guide}")


@app.command()
def status(url: str | None = None, json_output: bool = typer.Option(False, "--json")) -> None:
    """Show daemon status or inspect local memory, SSD and catalog."""
    try:
        with httpx.Client(trust_env=False, timeout=2) as client:
            response = client.get(f"{_daemon_url(url)}/api/status")
            response.raise_for_status()
            output(response.json()) if structured(json_output) else console.print_json(data=response.json())
            return
    except (httpx.RequestError, httpx.HTTPStatusError, ValueError) as exc:
        typer.echo(f"Daemon status unavailable ({exc}). Reading local inventory.", err=True)
    config = load_tarmac_config()
    console.print_json(data={
        "memory": probe_memory().model_dump(),
        "volume": VolumeGuard(config.storage).status().model_dump(),
        "catalog": {model.id: {"engine": model.engine, "path_exists": model.path.exists()}
                    for model in load_model_catalog().models},
    })


@app.command()
def models(json_output: bool = typer.Option(False, "--json")) -> None:
    """List the declarative model catalog."""
    if structured(json_output):
        output(daemon("GET", "/api/models"))
        return
    table = Table(box=box.MINIMAL, padding=(0, 0))
    for name in ("Model", "Modality", "Engine", "Tier", "GiB", "Exists"):
        table.add_column(name, no_wrap=True)
    table.add_column("Path", overflow="ellipsis")
    for model in load_model_catalog().models:
        table.add_row(
            model.id, model.modality, model.engine, model.tier, f"{model.est_ram_gb:g}",
            "yes" if model.path.expanduser().exists() else "no", str(model.path),
        )
    console.print(table)


@app.command()
def connect(
    target: Annotated[ConnectTarget | None, typer.Argument()] = None,
    apply: bool = typer.Option(False, "--apply"),
    yes: bool = typer.Option(False, "--yes"),
    json_output: bool = typer.Option(False, "--json"),
) -> None:
    """Preview local agent configuration or explicitly register Tarmac in Pi."""
    if apply and target is None:
        raise typer.BadParameter("--apply requires an explicit pi target.")
    if yes and not apply:
        raise typer.BadParameter("--yes requires --apply.")
    home = Path.home()
    catalog = load_model_catalog()
    targets = [target] if target is not None else list(ConnectTarget)
    if structured(json_output) or (apply and target != ConnectTarget.PI) or target in {ConnectTarget.CLAUDE, ConnectTarget.CURSOR, ConnectTarget.HARNESS}:
        if apply and not yes:
            typer.confirm(f"Install Tarmac MCP and Skill in {target.value}?", abort=True)
        results = [connect_agent(t.value, catalog, apply, home) for t in targets]
        output(results[0] if target else results)
        return
    for item in targets:
        typer.echo(f"{item.value}\n{preview_connection(item, catalog, home)}\n")
    if not apply:
        return
    if target != ConnectTarget.PI:
        raise typer.BadParameter("--apply is supported only for pi. Use the manual snippet above.")
    if not yes:
        typer.confirm("Register Tarmac in ~/.pi/agent/models.json and mcp.json after backing them up?", abort=True)
    try:
        result = apply_pi_connection(home, catalog)
        export_skill(home / ".pi/agent/skills/tarmac")
    except ConnectError as exc:
        _fail(str(exc))
    if result.backup_dir is None:
        typer.echo("Pi is already configured. Verify registration with: pi mcp list")
        return
    typer.echo(f"Backups: {result.backup_dir}")
    typer.echo("Verify registration: pi mcp list")
    typer.echo("Rollback:")
    for command in result.rollback_commands:
        typer.echo(command)


@app.command()
def up(host: str | None = None, port: int | None = None, mock: bool = False) -> None:
    """Run the local gateway in the foreground."""
    config = load_tarmac_config()
    catalog = load_model_catalog()
    registry = mock_registry(catalog) if mock else None
    if mock:
        config.memory.enforce_live_pressure = False
    uvicorn.run(
        create_app(config, catalog, registry),
        host=host if host is not None else config.server.host,
        port=port if port is not None else config.server.port,
        timeout_graceful_shutdown=3,
    )


@app.command("open")
def open_cli(no_browser: bool = False, wait_sec: float = typer.Option(15, min=0.25, max=300)) -> None:
    """Start the local daemon if needed and open the dashboard."""
    try:
        result = open_dashboard(load_tarmac_config(), open_browser=not no_browser, wait_sec=wait_sec)
    except (LauncherError, OSError, ValueError) as exc:
        _fail(str(exc))
    typer.echo(f"{'Started tarmacd' if result.started else 'Tarmac is running'} · {result.url}")
    if result.log_path:
        typer.echo(f"Log: {result.log_path}")


@app.command("stop")
def stop_cli() -> None:
    """Gracefully stop the daemon started by tarmac open."""
    try:
        pid = stop_daemon(load_tarmac_config())
    except (LauncherError, OSError, ValueError) as exc:
        _fail(str(exc))
    typer.echo(f"Stopped tarmacd (PID {pid})." if pid else "Tarmac daemon is already stopped or unmanaged.")


@app.command("install-launcher")
def install_launcher_cli(dry_run: bool = False, force: bool = False) -> None:
    """Install Tarmac.app and the three per-user terminal commands."""
    try:
        paths = install_launcher(project_root=resolve_tarmac_home(), dry_run=dry_run, force=force)
    except (LauncherError, OSError) as exc:
        _fail(str(exc))
    for path in paths:
        typer.echo(f"{'Would install' if dry_run else 'Installed'} {path}")


@app.command("uninstall-launcher")
def uninstall_launcher_cli() -> None:
    """Remove the Tarmac-owned app and terminal wrappers."""
    try:
        paths = uninstall_launcher()
    except OSError as exc:
        _fail(str(exc))
    for path in paths:
        typer.echo(f"Removed {path}")
    if not paths:
        typer.echo("No Tarmac launcher files were found.")


@app.command()
def run(
    model: str,
    prompt: str | None = typer.Argument(None),
    payload: str = typer.Option("{}", help="JSON object of engine parameters."),
    direct: bool = typer.Option(False, help="Run a managed adapter from this process."),
    url: str | None = None,
    path: Annotated[Path | None, typer.Option(help="Local input path for OCR.")] = None,
    ocr_prompt: Annotated[str | None, typer.Option("--prompt", help="Task prompt for OCR.")] = None,
) -> None:
    """Invoke a catalog model through the daemon or directly."""
    if direct and url is not None:
        raise typer.BadParameter("--url is only used for daemon requests")
    catalog = load_model_catalog()
    spec = next((item for item in catalog.models if item.id == model), None)
    if spec is None:
        _fail(f"Unknown model: {model}")
    try:
        values = json.loads(payload)
    except json.JSONDecodeError as exc:
        raise typer.BadParameter(f"Invalid JSON: {exc}", param_hint="--payload") from exc
    if not isinstance(values, dict):
        raise typer.BadParameter("Expected a JSON object", param_hint="--payload")
    if prompt is not None:
        if spec.modality in {Modality.LLM, Modality.VLM}:
            values["messages"] = [{"role": "user", "content": prompt}]
        else:
            field = {Modality.TTS: "input", Modality.ASR: "path", Modality.OCR: "path"}.get(
                spec.modality, "prompt",
            )
            values[field] = prompt
    if path is not None or ocr_prompt is not None:
        if spec.modality != Modality.OCR:
            raise typer.BadParameter("--path and --prompt are OCR options")
        if path is not None:
            if prompt is not None:
                raise typer.BadParameter("Provide the OCR path as a positional argument or --path")
            values["path"] = str(path)
        if ocr_prompt is not None:
            values["prompt"] = ocr_prompt
    request = InvokeRequest(model_id=model, payload=values)
    config = load_tarmac_config()
    if direct and not config.shared_gateway:
        scheduler = MemoryLeaseScheduler(
            config.memory, catalog, build_default_adapters(config.storage), VolumeGuard(config.storage),
        )

        async def invoke_direct() -> dict:
            try:
                return (await scheduler.invoke(request)).data
            finally:
                await scheduler.evict_all(include_micro=True)

        try:
            result = asyncio.run(invoke_direct())
        except (RuntimeError, LookupError, OSError, ValueError) as exc:
            _fail(str(exc))
    else:
        try:
            with httpx.Client(trust_env=False, timeout=3600) as client:
                response = client.post(f"{_daemon_url(url)}/api/invoke", json=request.model_dump(mode="json"),
                                       headers={"X-Tarmac-Source": "tarmac-cli"})
            response.raise_for_status()
            if response.headers.get("content-type", "").startswith("audio/"):
                output_path = response.headers.get(
                    "x-tarmac-output-path", response.headers.get("x-legion-output-path", ""),
                )
                result = {"path": unquote(output_path),
                          "media_type": response.headers["content-type"], "bytes": len(response.content)}
            else:
                result = response.json()
        except httpx.HTTPStatusError as exc:
            _fail(f"Inference failed ({exc.response.status_code}): {exc.response.text}")
        except (httpx.RequestError, ValueError) as exc:
            _fail(f"Daemon request failed: {exc}")
    if isinstance(result.get("audio"), bytes):
        result["bytes"] = len(result.pop("audio"))
    console.print_json(data=result)


@app.command()
def evict(model: str | None = None, all_models: bool = typer.Option(False, "--all"),
          url: str | None = None, json_output: bool = typer.Option(False, "--json")) -> None:
    """Unload a model or all non-micro models from the running daemon."""
    if bool(model) == all_models:
        raise typer.BadParameter("Choose exactly one of --model ID or --all")
    endpoint = "/api/onboard/clear" if all_models else f"/api/models/{quote(model, safe='')}/unload"
    deadline = load_tarmac_config().memory.drain_timeout_sec * len(load_model_catalog().models) + 10
    try:
        with httpx.Client(trust_env=False, timeout=deadline) as client:
            response = client.post(f"{_daemon_url(url)}{endpoint}")
            response.raise_for_status()
            console.print_json(data=response.json())
    except httpx.HTTPStatusError as exc:
        _fail(f"Eviction failed ({exc.response.status_code}): {exc.response.text}")
    except (httpx.RequestError, json.JSONDecodeError) as exc:
        _fail(f"Daemon request failed: {exc}")


def _is_valid_messages(items: object) -> bool:
    return (
        isinstance(items, list)
        and bool(items)
        and all(
            isinstance(item, dict)
            and isinstance(item.get("role"), str)
            and bool(item["role"].strip())
            for item in items
        )
    )


def _load_prefill_payload(file: Path | None, text: str | None) -> tuple[list[dict], dict]:
    if (file is None) == (text is None):
        raise typer.BadParameter("Provide exactly one of --file or --text")
    extra: dict = {}
    if text is not None:
        if not text.strip():
            raise typer.BadParameter("--text must be non-empty")
        return [{"role": "user", "content": text}], extra
    assert file is not None
    try:
        raw = sys.stdin.read() if str(file) == "-" else file.expanduser().read_text(encoding="utf-8")
    except UnicodeDecodeError:
        _fail(f"Prefill file is not valid UTF-8: {file}")
    except OSError as exc:
        _fail(f"Could not read prefill file {file}: {exc}")
    if not raw.strip():
        _fail(f"Prefill file is empty: {file}")
    try:
        parsed = json.loads(raw)
    except ValueError:
        return [{"role": "user", "content": raw}], extra
    if _is_valid_messages(parsed):
        return parsed, extra
    if isinstance(parsed, dict) and "messages" in parsed:
        if not _is_valid_messages(parsed["messages"]):
            _fail("Invalid JSON messages payload: 'messages' must be a non-empty list of objects with a non-empty 'role'")
        if isinstance(parsed.get("tools"), list):
            extra["tools"] = parsed["tools"]
        return parsed["messages"], extra
    return [{"role": "user", "content": raw}], extra


@app.command()
def prefill(
    model: Annotated[str, typer.Option("--model", "-m", help="Target model ID or alias.")],
    file: Annotated[
        Path | None,
        typer.Option("--file", "-f", help="Path to a text or JSON messages file ('-' for stdin)."),
    ] = None,
    text: Annotated[str | None, typer.Option("--text", "-t", help="Inline prompt text to warm.")] = None,
    url: Annotated[str | None, typer.Option("--url", help="Gateway base URL (default: local Tarmac gateway).")] = None,
    ttl: Annotated[float, typer.Option("--ttl", min=0.0, max=86400.0, help="Prefix dedup TTL in seconds.")] = 60.0,
    source: Annotated[str, typer.Option("--source", help="Caller source tag.")] = "speculative-prefill",
    timeout: Annotated[float, typer.Option("--timeout", min=0.5, help="HTTP timeout in seconds.")] = 30.0,
    json_output: bool = typer.Option(False, "--json"),
) -> None:
    """Warm KV prefix cache on an already-loaded idle model via POST /api/prefill."""
    messages, extra = _load_prefill_payload(file, text)
    body = {"model": model, "messages": messages, "ttl_sec": ttl, "source": source, **extra}
    try:
        with httpx.Client(trust_env=False, timeout=timeout) as client:
            response = client.post(
                f"{_daemon_url(url)}/api/prefill",
                json=body,
                headers={"X-Tarmac-Source": source},
            )
        response.raise_for_status()
        data = response.json()
    except httpx.HTTPStatusError as exc:
        _fail(f"Prefill failed ({exc.response.status_code}): {exc.response.text}")
    except (httpx.RequestError, ValueError) as exc:
        _fail(f"Daemon request failed: {exc}")
    output(data) if structured(json_output) else console.print_json(data=data)


@app.command()
def doctor(
    check_remote: bool = typer.Option(False, "--check-remote"),
    json_output: bool = typer.Option(False, "--json"),
) -> None:
    """Inspect the local engines, storage isolation and memory budgets."""
    report = asyncio.run(run_doctor(load_tarmac_config(), load_model_catalog(), check_remote=check_remote))
    if structured(json_output):
        typer.echo(report.model_dump_json())
        return
    table = Table(title="Tarmac engine doctor")
    for column in ("Engine", "Installed version", "Health", "Notes"):
        table.add_column(column, overflow="fold")
    for engine in report.engines:
        inventory = []
        if engine.commit_date is not None:
            worktree = "clean" if engine.clean else "check worktree"
            inventory.append(f"Git {engine.commit_date} · {worktree}")
        if engine.reclaimable_gib:
            inventory.append(f"Reviewable disk use: {engine.reclaimable_gib:g} GiB")
        notes = [
            *inventory, *engine.notes, *engine.tips,
            *(f"{item.name} ({item.size_gib:g} GiB)" for item in engine.siblings),
            *(f"Remote {key}: {value}" for key, value in engine.remote_versions.items()),
        ]
        table.add_row(
            engine.engine, Text(engine.version or "Unknown"),
            "[green]Healthy[/]" if engine.healthy else "[yellow]Check[/]", Text("\n".join(notes)),
        )
    console.print(table)
    typer.echo(f"SSD: {report.volume.message}; cache and output isolation: {'ready' if report.caches_isolated else 'check'}")
    for model in report.models:
        for note in model.notes:
            typer.echo(f"{model.model_id}: {note}")
    for sync in report.client_sync:
        state = "not registered" if not sync.registered else ("OK" if sync.consistent else "DRIFT")
        typer.echo(f"Client sync ({sync.client}): {state} ({sync.checked_models} models checked · {sync.path})")
        for drift in sync.drifts:
            typer.echo(f"  [{drift.severity.upper()}] {drift.message}")
    for tip in (*report.tips, *report.legacy_warnings):
        typer.echo(tip)


@app.command("verify-config")
def verify_config(
    catalog_path: Annotated[Path | None, typer.Option("--catalog")] = None,
    pi_models: Annotated[Path | None, typer.Option("--pi-models")] = None,
    require_registered: bool = typer.Option(False, "--require-registered"),
    include_discovered: bool = typer.Option(False, "--include-discovered"),
    check_engine_configs: bool = typer.Option(True, "--check-engine-configs/--no-check-engine-configs"),
    json_output: bool = typer.Option(False, "--json"),
) -> None:
    """Verify Pi client model configuration matches Tarmac's model capability truth."""
    config = load_tarmac_config()
    catalog = load_model_catalog(catalog_path)
    report = check_pi_models_consistency(
        Path.home(),
        catalog,
        expected_base_url=f"http://{config.server.host}:{config.server.port}/v1",
        require_registered=require_registered,
        include_discovered=include_discovered,
        check_engine_configs=check_engine_configs,
        pi_models_path=pi_models,
    )
    if structured(json_output):
        typer.echo(report.model_dump_json(indent=2))
    else:
        state = "PASS" if report.consistent else "FAIL"
        typer.echo(f"Client sync ({report.client}): {state} ({report.checked_models} models · {report.path})")
        for drift in report.drifts:
            typer.echo(f"  [{drift.severity.upper()}] {drift.message}")
    if not report.consistent:
        raise typer.Exit(1)


@snapshot_app.command("capture")
def snapshot_capture(
    output_path: Annotated[Path | None, typer.Option("--output", "-o")] = None,
    catalog_path: Annotated[Path | None, typer.Option("--catalog")] = None,
    pi_models: Annotated[Path | None, typer.Option("--pi-models")] = None,
    app_path: Annotated[Path, typer.Option("--app-path")] = DEFAULT_APP_PATH,
    json_output: bool = typer.Option(False, "--json"),
) -> None:
    """Capture a pre/post-update snapshot of catalog, Pi models.json, and Tarmac.app signature."""
    snapshot = capture_release_snapshot(
        catalog_path=catalog_path, pi_models_path=pi_models, app_path=app_path,
    )
    payload = snapshot.model_dump_json(indent=2) + "\n"
    if output_path is not None:
        dest = output_path.expanduser()
        dest.parent.mkdir(parents=True, exist_ok=True)
        _atomic_write(dest, payload.encode("utf-8"))
        if structured(json_output):
            typer.echo(payload, nl=False)
        else:
            typer.echo(f"Snapshot written to {dest}")
        return
    typer.echo(payload, nl=False)


@snapshot_app.command("compare")
def snapshot_compare(
    before_path: Annotated[Path, typer.Argument()],
    after_path: Annotated[Path | None, typer.Option("--after")] = None,
    catalog_path: Annotated[Path | None, typer.Option("--catalog")] = None,
    pi_models: Annotated[Path | None, typer.Option("--pi-models")] = None,
    app_path: Annotated[Path, typer.Option("--app-path")] = DEFAULT_APP_PATH,
    strict_signature: bool = typer.Option(False, "--strict-signature"),
    json_output: bool = typer.Option(False, "--json"),
) -> None:
    """Compare a pre-update snapshot against a post-update snapshot or current host state."""
    try:
        before = ReleaseSnapshot.model_validate_json(before_path.expanduser().read_text(encoding="utf-8"))
        after = (
            ReleaseSnapshot.model_validate_json(after_path.expanduser().read_text(encoding="utf-8"))
            if after_path is not None
            else capture_release_snapshot(catalog_path=catalog_path, pi_models_path=pi_models, app_path=app_path)
        )
    except (OSError, ValueError) as exc:
        _fail(f"Could not load snapshot: {exc}")
    result = compare_release_snapshots(before, after, strict_signature=strict_signature)
    failed = not result.passed
    if structured(json_output):
        typer.echo(result.model_dump_json(indent=2))
    else:
        typer.echo(f"Snapshot comparison: {'FAIL' if failed else 'PASS'} ({len(result.errors)} errors, {len(result.warnings)} warnings)")
        for warning in result.warnings:
            typer.echo(f"  [WARNING] {warning.message}")
        for error in result.errors:
            typer.echo(f"  [ERROR] {error.message}", err=True)
    if failed:
        raise typer.Exit(1)


def _print_plans(plans: list[UpgradePlan]) -> None:
    for plan in plans:
        typer.echo(f"{plan.engine}: {plan.current_version or 'unknown'} → {plan.target_version or 'unspecified'}")
        typer.echo(f"  {plan.strategy} · {'eligible for explicit apply' if plan.safe_auto_apply else 'manual'}")
        typer.echo(f"  {plan.backup_note}")
        for title, items in (
            ("Commands", plan.commands), ("Post-checks", plan.post_checks), ("Rollback", plan.rollback_commands),
        ):
            for command in items:
                typer.echo(f"  {title}: {command}")


def _apply_cli(engine: str, check_remote: bool) -> dict:
    config = load_tarmac_config()
    origin = _daemon_url(None)
    if not _loopback(urlsplit(origin).hostname):
        raise UpgradeError("Set the configured gateway host to loopback before applying an upgrade.")
    try:
        with httpx.Client(trust_env=False, timeout=600) as client:
            resp = client.post(
                f"{origin}/api/engines/upgrades/apply", params={"check_remote": check_remote},
                json={"engine": engine, "dry_run": False},
            )
    except httpx.ConnectError as exc:
        cause = exc.__cause__
        if not isinstance(getattr(cause, "__context__", None), ConnectionRefusedError):
            raise UpgradeError("Could not verify the local gateway connection.") from None
        result = asyncio.run(apply_upgrade(
            engine, config, load_model_catalog(), dry_run=False, check_remote=check_remote,
        ))
        return result.model_dump(mode="json")
    if not resp.is_success:
        detail = resp.json().get("detail")
        raise UpgradeError(detail if isinstance(detail, str) else f"Gateway refused the upgrade (HTTP {resp.status_code}).")
    return resp.json()


@app.command()
def upgrade(
    engine: Annotated[str | None, typer.Argument()] = None,
    check_remote: bool = typer.Option(False, "--check-remote"),
    apply: bool = typer.Option(False, "--apply"),
    yes: bool = typer.Option(False, "--yes"),
) -> None:
    """Preview any engine upgrade or explicitly apply one reversible upgrade."""
    if apply and engine is None:
        raise typer.BadParameter("--apply requires an explicit ENGINE")
    try:
        plans = asyncio.run(plan_upgrades(
            load_tarmac_config(), load_model_catalog(), engine_name=engine, check_remote=check_remote,
        ))
        _print_plans(plans)
        if apply and engine is not None:
            if not plans[0].safe_auto_apply:
                raise UpgradeError(plans[0].backup_note)
            if not yes:
                typer.confirm(f"Apply this upgrade to {engine}?", abort=True)
            console.print_json(data=_apply_cli(engine, check_remote))
    except (UpgradeError, VolumeUnavailableError, httpx.HTTPError, ValueError) as exc:
        _fail(str(exc) if isinstance(exc, UpgradeError) else "Engine upgrade could not complete.")


@scaffold_app.command("adapter")
def scaffold_adapter_cli(
    engine: str,
    modality: Annotated[Modality, typer.Option("--modality")],
    write: bool = typer.Option(False, "--write"),
    force: bool = typer.Option(False, "--force"),
) -> None:
    """Preview or generate a local engine adapter and matching test."""
    if force and not write:
        raise typer.BadParameter("--force requires --write")
    root = Path.cwd()
    try:
        scaffold = scaffold_adapter(engine, modality, project_root=root, dry_run=not write, force=force)
    except (OSError, ValueError) as exc:
        _fail(str(exc))
    for path, content in scaffold.files.items():
        typer.echo(f"{'Wrote' if write else 'Preview'} {path.relative_to(root)}")
        if not write:
            typer.echo(content)
    for name, snippet in (
        ("config/models.yaml (under models:)", scaffold.catalog_snippet),
        ("src/tarmac/adapters/registry.py", scaffold.registry_snippet),
    ):
        typer.echo(name)
        typer.echo(snippet)
