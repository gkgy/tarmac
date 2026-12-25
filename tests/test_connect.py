import json
import shlex
import stat
import subprocess
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import httpx
import pytest
from typer.testing import CliRunner

from tarmac.cli import app
from tarmac.gateway.app import create_app
from tarmac.registry import connect

PROVIDER_SECRET = "TEST_CLOUD_API_KEY"
MCP_SECRET = "TEST_PRIVATE_MCP_TOKEN"
MODELS = {"$schema": "https://pi.dev/schemas/models.schema.json", "providers": {
    "original": {"baseUrl": "https://example.test/v1", "apiKey": PROVIDER_SECRET, "models": [{"id": "existing"}]},
}}
MCP = {"mcpServers": {
    "private": {"command": "local-executable", "env": {"SECRET": MCP_SECRET}}, "other": {"url": "https://example.test"},
}}


@pytest.fixture
def pi_home(tmp_path, monkeypatch, catalog):
    home = tmp_path / "Home with spaces"
    agent = home / ".pi" / "agent"
    agent.mkdir(parents=True)
    models, mcp = agent / "models.json", agent / "mcp.json"
    for file, value in ((models, MODELS), (mcp, MCP)):
        file.write_text(json.dumps(value), encoding="utf-8")
    monkeypatch.setattr(Path, "home", lambda: home)
    monkeypatch.setattr("tarmac.cli.load_model_catalog", lambda: catalog)
    return home, models, mcp


def backup_root(home):
    return home / "Library" / "Application Support" / "Tarmac" / "connect-backups"


def snapshot(path):
    return path.read_bytes(), path.stat().st_mtime_ns


def test_pi_cli_dry_run_is_read_only(pi_home):
    home, models, mcp = pi_home
    before = {file: snapshot(file) for file in (models, mcp)}
    result = CliRunner().invoke(app, ["connect", "pi"])
    assert result.exit_code == 0, result.output
    assert "Pi MCP registration: absent" in result.output
    assert "Pi model provider: absent" in result.output
    assert '"api": "openai-completions"' in result.output
    assert '"apiKey": "tarmac-local"' in result.output
    assert '"baseUrl": "http://127.0.0.1:19000/v1"' in result.output
    assert '"warm-a"' in result.output and '"warm-b"' in result.output
    assert '"contextWindow": 32768' in result.output and '"maxTokens": 8192' in result.output
    assert '"exclusive"' not in result.output and '"speech"' not in result.output
    assert "pi mcp add tarmac -- ~/.local/bin/tarmac-mcp" in result.output
    assert PROVIDER_SECRET not in result.output and MCP_SECRET not in result.output
    assert {file: snapshot(file) for file in (models, mcp)} == before
    assert not backup_root(home).exists()


def test_connect_cli_all_targets_and_explicit_apply_only(pi_home):
    home, *_ = pi_home
    runner = CliRunner()
    result = runner.invoke(app, ["connect"])
    assert result.exit_code == 0
    assert all(target in result.output.splitlines() for target in ("pi", "codex", "opencode", "generic"))
    assert "[mcp_servers.tarmac]" in result.output and str(home / ".local/bin/tarmac-mcp") in result.output
    assert "Responses API" in result.output and '"npm": "@ai-sdk/openai-compatible"' in result.output
    assert '"base_url": "http://127.0.0.1:19000/v1"' in result.output
    for target in ("codex", "opencode", "generic"):
        refusal = runner.invoke(app, ["connect", target, "--apply", "--yes"])
        assert refusal.exit_code == 0, refusal.output
        assert json.loads(refusal.output)["applied"]
    assert runner.invoke(app, ["connect", "--apply", "--yes"]).exit_code != 0
    assert not backup_root(home).exists()


def test_pi_cli_apply_preserves_files_and_backups_and_prints_rollback(pi_home):
    home, models, mcp = pi_home
    original = {file: file.read_bytes() for file in (models, mcp)}
    runner = CliRunner()
    confirm = runner.invoke(app, ["connect", "pi", "--apply"], input="n\n")
    assert confirm.exit_code != 0 and "after backing them up?" in confirm.output
    assert not backup_root(home).exists()

    applied = runner.invoke(app, ["connect", "pi", "--apply", "--yes"])
    assert applied.exit_code == 0, applied.output
    assert PROVIDER_SECRET not in applied.output and MCP_SECRET not in applied.output
    assert "pi mcp list" in applied.output
    backup, = (path for path in backup_root(home).iterdir() if path.is_dir())
    assert stat.S_IMODE(backup.stat().st_mode) == 0o700
    assert all((backup / path.name).read_bytes() == contents for path, contents in original.items())
    assert all(stat.S_IMODE((backup / path.name).stat().st_mode) == 0o600 for path in original)

    model_config = json.loads(models.read_bytes())
    mcp_config = json.loads(mcp.read_bytes())
    provider = model_config["providers"].pop("tarmac")
    assert provider["apiKey"] == "tarmac-local"
    assert [model["id"] for model in provider["models"]] == ["warm-a", "warm-b", "warm-c"]
    assert provider["models"][1]["input"] == ["text", "image"]
    assert mcp_config["mcpServers"].pop("tarmac") == {"command": "~/.local/bin/tarmac-mcp"}
    assert model_config == MODELS and mcp_config == MCP
    assert all(stat.S_IMODE(path.stat().st_mode) == 0o600 for path in original)
    preview = runner.invoke(app, ["connect", "pi"])
    assert "Pi MCP registration: present" in preview.output and "Pi model provider: present" in preview.output

    first_apply = {path: snapshot(path) for path in original}
    again = runner.invoke(app, ["connect", "pi", "--apply", "--yes"])
    assert "Pi is already configured" in again.output and again.exit_code == 0
    assert {path: snapshot(path) for path in original} == first_apply
    assert [p for p in backup_root(home).iterdir() if p.is_dir()] == [backup]

    rollback_cmds = [shlex.split(line) for line in applied.output.splitlines() if line.startswith("cp -- ")]
    assert [[Path(source), Path(dest)] for _, _, source, dest in rollback_cmds] == [
        [backup / path.name, path] for path in original
    ]
    for command in rollback_cmds:
        subprocess.run(command, check=True)
    assert all(path.read_bytes() == contents for path, contents in original.items())


def test_pi_apply_creates_missing_documents_and_concurrent_retry_is_idempotent(tmp_path, catalog):
    with ThreadPoolExecutor(max_workers=2) as pool:
        pending = [pool.submit(connect.apply_pi_connection, tmp_path, catalog) for _ in range(2)]
        results = [job.result() for job in pending]
    applied, = (result for result in results if result.backup_dir)
    assert list(applied.backup_dir.iterdir()) == []
    assert connect.inspect_pi(tmp_path).pi_mcp_connected
    assert connect.inspect_pi(tmp_path).pi_models_connected
    assert len(applied.rollback_commands) == 2
    for command in applied.rollback_commands:
        args = shlex.split(command)
        assert args[:2] == ["rm", "--"] and Path(args[-1]).is_relative_to(tmp_path / ".pi")
        subprocess.run(args, check=True)
    assert not connect.inspect_pi(tmp_path).pi_mcp_connected
    assert not connect.inspect_pi(tmp_path).pi_models_connected


def test_pi_apply_rolls_back_first_write_when_second_fails(pi_home, catalog, monkeypatch):
    home, models, mcp = pi_home
    write = connect._atomic_write
    original = {file: file.read_bytes() for file in (models, mcp)}

    def fail_mcp(path, payload):
        if path == mcp:
            raise OSError(MCP_SECRET)
        return write(path, payload)

    monkeypatch.setattr(connect, "_atomic_write", fail_mcp)
    with pytest.raises(connect.ConnectError, match="Backups:") as error:
        connect.apply_pi_connection(home, catalog)
    assert MCP_SECRET not in str(error.value)
    assert all(path.read_bytes() == contents for path, contents in original.items())
    backup, = (path for path in backup_root(home).iterdir() if path.is_dir())
    assert all((backup / path.name).read_bytes() == contents for path, contents in original.items())


def test_pi_apply_refuses_invalid_existing_config_without_disclosing_it(pi_home, catalog):
    home, models, mcp = pi_home
    mcp.write_text(f'{{"mcpServers": "{MCP_SECRET}"}}', encoding="utf-8")
    original = {file: snapshot(file) for file in (models, mcp)}
    with pytest.raises(connect.ConnectError, match="mcpServers object") as error:
        connect.apply_pi_connection(home, catalog)
    assert MCP_SECRET not in str(error.value)
    assert {file: snapshot(file) for file in (models, mcp)} == original


async def test_connect_api_only_exposes_status_and_stable_config(pi_home, config, catalog, registry, guard, memory):
    _, models, mcp = pi_home
    models.write_text(json.dumps({"providers": {"tarmac": {"apiKey": PROVIDER_SECRET}}}), encoding="utf-8")
    before = {file: snapshot(file) for file in (models, mcp)}
    gateway = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=gateway), base_url="http://127.0.0.1:19000", trust_env=False,
    ) as client:
        result = await client.get("/api/connect")
        assert result.status_code == 200 and result.headers["cache-control"] == "no-store"
        assert result.json() == {
            "pi_mcp_connected": False, "pi_models_connected": True,
            "openai_base_url": "http://127.0.0.1:19000/v1", "mcp_command": "~/.local/bin/tarmac-mcp",
        }
        assert PROVIDER_SECRET not in result.text and MCP_SECRET not in result.text
        assert (await client.post("/api/connect", json={"apply": True})).status_code == 405
    assert {file: snapshot(file) for file in (models, mcp)} == before


def test_orca_catalog_uses_pi_display_label_and_retains_model_ids(catalog):
    from tarmac.registry.connect import _pi_entries
    models = _pi_entries(catalog)["providers"]["models"]
    assert models and all(m["name"].endswith("〔Tarmac〕") for m in models)
    assert {m["id"] for m in models} == {"warm-a", "warm-b", "warm-c"}


def test_orca_sync_changes_only_registered_tarmac_models(pi_home, catalog):
    from tarmac.registry.connect import apply_pi_connection
    home, models, mcp = pi_home
    doc = json.loads(models.read_text())
    doc["providers"]["tarmac"] = {"baseUrl": "http://127.0.0.1:19000/v1", "apiKey": "existing",
                                  "headers": {"X-Custom": "keep"}, "models": []}
    models.write_text(json.dumps(doc))
    other = {k: v for k, v in doc["providers"].items() if k != "tarmac"}
    old_mcp = mcp.read_bytes()
    assert apply_pi_connection(home, catalog, sync_models=True).backup_dir
    now = json.loads(models.read_text())["providers"]
    assert {k: v for k, v in now.items() if k != "tarmac"} == other
    assert now["tarmac"]["headers"] == {"X-Custom": "keep", "X-Tarmac-Catalog": "2"}
    assert now["tarmac"]["apiKey"] == "existing" and mcp.read_bytes() == old_mcp
    assert apply_pi_connection(home, catalog, sync_models=True).backup_dir is None


def test_verified_vision_models_publish_image_input_to_orca():
    from tarmac.config import load_model_catalog

    catalog = load_model_catalog(Path(__file__).resolve().parents[1] / "config/models.yaml")
    models = {m["id"]: m for m in connect._pi_entries(catalog)["providers"]["models"]}
    for model_id in (
        "splash-qwen3.8-27b-q8", "qwen3.6-35b-mlx", "qwen3.8-27b-mlx-4bit",
        "inkling-2-mini-gguf", "inkling-2-mini-strata", "inkling-2-mini-sq-20-abliterated",
        "qwen-flash-next-splash", "SC117-Qwen3.8-Flash-Next-Q2_0", "Qwen3.8-27B-Uncensored-Q8_0",
    ):
        assert models[model_id]["input"] == ["text", "image"], model_id
