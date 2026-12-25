from pathlib import Path

import pytest

from tarmac.config import load_model_catalog, load_tarmac_config


def test_official_sq20_project_context():
    catalog = load_model_catalog(Path(__file__).resolve().parents[1] / "config/models.yaml")
    model = next(model for model in catalog.models if model.id == "inkling-2-mini-strata")
    assert model.engine_config["context_size"] == 40960
    assert model.engine_config["working_context"] == 40960


def test_defaults_resolve_outside_project(tmp_path, monkeypatch):
    project = Path(__file__).resolve().parents[1]
    monkeypatch.delenv("TARMAC_HOME", raising=False)
    monkeypatch.chdir(tmp_path)

    assert load_tarmac_config().database.path == project / "data/tarmac.sqlite3"
    assert load_model_catalog() == load_model_catalog(project / "config/models.yaml")


def test_default_config_prefers_tarmac_and_falls_back_to_legion(tmp_path, monkeypatch):
    config_text = Path("config/tarmac.yaml").read_text(encoding="utf-8")
    monkeypatch.delenv("TARMAC_HOME", raising=False)
    monkeypatch.chdir(tmp_path)
    directory = tmp_path / "config"
    directory.mkdir()
    (directory / "legion.yaml").write_text(
        config_text.replace("data/tarmac.sqlite3", "data/legion.db"), encoding="utf-8",
    )
    assert load_tarmac_config().database.path == tmp_path / "data/legion.db"
    (directory / "tarmac.yaml").write_text(config_text, encoding="utf-8")
    assert load_tarmac_config().database.path == tmp_path / "data/tarmac.sqlite3"
    assert load_tarmac_config(directory / "tarmac.yaml").database.path == Path("data/tarmac.sqlite3")
    with pytest.raises(FileNotFoundError):
        load_tarmac_config(directory / "missing.yaml")


def test_tarmac_home_takes_precedence_over_cwd(tmp_path, monkeypatch):
    config_text = Path("config/tarmac.yaml").read_text(encoding="utf-8")
    catalog_text = Path("config/models.yaml").read_text(encoding="utf-8")
    for root, database in ((tmp_path, "cwd.db"), (tmp_path / "override", "override.db")):
        (root / "config").mkdir(parents=True)
        (root / "config/tarmac.yaml").write_text(
            config_text.replace("data/tarmac.sqlite3", database), encoding="utf-8",
        )
    (tmp_path / "override/config/models.yaml").write_text(
        catalog_text.replace("splash-qwen4-35b-a3b-q6k", "override-model"), encoding="utf-8",
    )
    monkeypatch.chdir(tmp_path)
    monkeypatch.setenv("TARMAC_HOME", "override")

    assert load_tarmac_config().database.path == tmp_path / "override/override.db"
    assert load_model_catalog() == load_model_catalog(tmp_path / "override/config/models.yaml")
