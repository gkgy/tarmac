import plistlib
from pathlib import Path

from typer.testing import CliRunner

from tarmac.cli import app
from tarmac.config import load_model_catalog
from tarmac.registry.migrate import plan_migration, render_migration_markdown


def create_agents(home):
    root = home / "Library/LaunchAgents"
    root.mkdir(parents=True)
    inputs = {
        "local.strata-inkling-sq20": {"ProgramArguments": ["server.py", "--port", "18084"]},
        "local.strata-inkling-sq20-abliterated": {"EnvironmentVariables": {"PORT": "19101"}},
        "local.pi-local-switch": {"ProgramArguments": ["switch_proxy.py", "--port=19000", "--token=secret"]},
        "local.model-night-rest": {},
        "local.inkling2-mini": {"ProgramArguments": ["llama-server", "--port", "18083"]},
        "local.qwen35b.omlx": {"ProgramArguments": ["omlx", "--port", "19101"]},
        "local.splash.qwen-uncensored": {},
        "local.unrelated": {},
    }
    for label, details in inputs.items():
        body = {"Label": label, **details}
        (root / f"{label}.plist").write_bytes(plistlib.dumps(body, fmt=plistlib.FMT_BINARY))
    (root / "bad-splash.plist").write_text("not a valid plist")
    (root / "symlink-splash.plist").symlink_to(root / "local.unrelated.plist")
    return root


def test_migration_uses_catalog_and_reports_port_and_residency_risks(tmp_path):
    home = tmp_path / "test home"
    root = create_agents(home)
    before = {path: path.read_bytes() for path in root.iterdir()}
    entries = {entry.service.label: entry for entry in plan_migration(home, load_model_catalog(), 19000)}
    assert len(entries) == 7
    assert entries["local.strata-inkling-sq20"].target == "inkling-2-mini-strata (strata)"
    assert "duplicate model residency" in " ".join(entries["local.strata-inkling-sq20"].notes)
    assert "catalog entry needs verification" in entries["local.strata-inkling-sq20-abliterated"].target
    assert "managed port range" in " ".join(entries["local.qwen35b.omlx"].notes)
    assert "multiple legacy agents" in " ".join(entries["local.qwen35b.omlx"].notes)
    assert "conflicts with the Tarmac gateway" in " ".join(entries["local.pi-local-switch"].notes)
    splash = entries["local.splash.qwen-uncensored"]
    assert splash.ports == [8000] and "keep its backing service running" in " ".join(splash.notes)
    assert entries["local.inkling2-mini"].target == "inkling-2-mini-gguf (llama_cpp)"
    report = render_migration_markdown(list(entries.values()), home)
    assert 'launchctl bootout "gui/$(id -u)"' in report and 'launchctl bootstrap "gui/$(id -u)"' in report
    assert f"'{root / 'local.model-night-rest.plist'}'" in report
    assert "migration-backups" in report and "secret" not in report
    assert before == {path: path.read_bytes() for path in root.iterdir()}


def test_migrate_cli_writes_only_the_requested_guide(tmp_path, monkeypatch):
    home = tmp_path / "home"
    root = create_agents(home)
    monkeypatch.setattr(Path, "home", classmethod(lambda cls: home))
    guide = tmp_path / "docs/migration_plan.md"
    runner = CliRunner()
    for _ in range(2):
        result = runner.invoke(app, ["migrate", "--write-guide", str(guide)])
        assert result.exit_code == 0, result.output
        assert "Legacy LaunchAgent migration plan" in result.output
        assert guide.read_text().startswith("# Tarmac legacy LaunchAgent migration plan")
    blocked = root / "report.md"
    alias = tmp_path / "alias"
    alias.symlink_to(root, target_is_directory=True)
    assert runner.invoke(app, ["migrate", "--write-guide", str(alias / blocked.name)]).exit_code == 1
    assert not blocked.exists()
    unrelated = tmp_path / "README.md"
    unrelated.write_text("# Project")
    assert runner.invoke(app, ["migrate", "--write-guide", str(unrelated)]).exit_code == 1
    assert unrelated.read_text() == "# Project"
