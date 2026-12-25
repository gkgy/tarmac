import asyncio
import importlib
import runpy
import subprocess
from pathlib import Path
from sys import executable

import pytest
import yaml
from typer.testing import CliRunner

from tarmac.adapters import __path__ as adapter_paths
from tarmac.cli import app
from tarmac.models import ModelCatalog
from tarmac.registry.scaffold import scaffold_adapter


async def test_scaffold_preview_write_and_generated_contract(tmp_path, storage, transport, monkeypatch):
    preview = scaffold_adapter("demo_embed", "embedding", project_root=tmp_path)
    assert all(not path.exists() for path in preview.files)
    assert not (tmp_path / "src").exists()
    catalog = ModelCatalog.model_validate(yaml.safe_load("models:\n" + preview.catalog_snippet))
    assert catalog.models[0].engine == "demo_embed" and catalog.models[0].modality == "embedding"
    assert "from tarmac.adapters.demo_embed import DemoEmbedAdapter" in preview.registry_snippet

    scaffold = scaffold_adapter("demo_embed", "embedding", project_root=tmp_path, dry_run=False)
    for path, text in scaffold.files.items():
        assert path.read_text() == text
        compile(text, str(path), "exec")
    ruff = Path(executable).with_name("ruff")
    proc = await asyncio.to_thread(
        subprocess.run,
        [str(ruff), "check", "--config", 'lint.isort.known-first-party=["tarmac"]', *map(str, scaffold.files)],
        capture_output=True, text=True, check=False,
    )
    assert proc.returncode == 0, proc.stdout + proc.stderr
    adapter, test = scaffold.files
    monkeypatch.setattr("tarmac.adapters.__path__", [*adapter_paths, str(adapter.parent)])
    importlib.invalidate_caches()
    new_adapter = importlib.import_module("tarmac.adapters.demo_embed")
    assert new_adapter.DemoEmbedAdapter.supported_modalities == {"embedding"}
    contract = runpy.run_path(str(test))["test_demo_embed_local_contract"]
    await contract(storage, transport)


def test_scaffold_cli_write_controls(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    cli = CliRunner()

    def invoke(*opts):
        return cli.invoke(app, ["scaffold", "adapter", "demo_embed", "--modality", "embedding", *opts])

    assert invoke().exit_code == 0
    assert not (tmp_path / "src").exists()
    assert invoke("--force").exit_code != 0
    assert invoke("--write").exit_code == 0
    adapter = tmp_path / "src/tarmac/adapters/demo_embed.py"
    adapter.write_text("# edited\n")
    assert invoke("--write").exit_code != 0
    assert adapter.read_text() == "# edited\n"
    assert invoke("--write", "--force").exit_code == 0
    assert "class DemoEmbedAdapter" in adapter.read_text()


@pytest.mark.parametrize("engine", ["../escape", "Upper", "class", "with-dash", "base", "registry"])
def test_scaffold_validates_engine_name(engine, tmp_path):
    with pytest.raises(ValueError, match="snake_case"):
        scaffold_adapter(engine, "embedding", project_root=tmp_path, dry_run=False)
    assert not list(tmp_path.iterdir())


def test_scaffold_rejects_unknown_modality_and_symlinked_project_directory(tmp_path):
    with pytest.raises(ValueError, match="not a valid Modality"):
        scaffold_adapter("demo", "missing", project_root=tmp_path)
    elsewhere = tmp_path / "elsewhere"
    elsewhere.mkdir()
    project = tmp_path / "project"
    project.mkdir()
    (project / "src").symlink_to(elsewhere)
    with pytest.raises(ValueError, match="within the project"):
        scaffold_adapter("demo", "embedding", project_root=project, dry_run=False)
    assert not list(elsewhere.iterdir())
