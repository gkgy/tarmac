import json

import yaml

from tarmac.gateway.onboard import Naming
from tarmac.registry import branding, naming


def test_narrow_capsule_sync_and_restore(tmp_path, config, catalog, monkeypatch):
    monkeypatch.setenv("HOME", str(tmp_path))
    model = catalog.models[1].model_copy(update={"id": "qwen4", "name": "Qwen4 35B-A3B 无限制 · Q6_K · Splash", "engine": "splash"})
    catalog.models = [model]
    labels = branding.names(catalog, "plane_icon", "ultra_short")
    assert labels["qwen4"] == "✈️ Qw4-35B Q6·Spl"
    assert branding.cell_width(labels["qwen4"]) <= 18
    assert branding.aliases(catalog, config)["✈️ Qwen4-35B Q6·Splash"] == model
    clients = naming.client_files(tmp_path)
    pi = {"providers": {"tarmac": {"baseUrl": naming.OPENAI_BASE_URL,
          "models": [{"id": "qwen4", "name": "Old title", "maxTokens": 8192}]}}}
    harness = [{"id": "llm-pi-ai", "config": {"providers": {"tarmac": {
        "baseURL": naming.OPENAI_BASE_URL, "displayName": "Tarmac", "models": [{"id": "qwen4", "name": "Old title"}]}}}}]
    clients["pi"].parent.mkdir(parents=True)
    clients["harness"].parent.mkdir(parents=True)
    clients["pi"].write_text(json.dumps(pi))
    clients["harness"].write_text("# keep this comment\n" + yaml.safe_dump(harness))
    originals = {p: p.read_bytes() for p in clients.values() if p.exists()}
    config_dir = tmp_path / "config"
    config_dir.mkdir()
    change = Naming(badge_style="plane_icon", verbosity="ultra_short", model_id="qwen4", custom_alias="My Q", sync=True)
    preview = naming.configure(catalog, config, config_dir, change.model_copy(update={"dry_run": True}))
    assert preview["models"] == {"qwen4": "✈️ My Q"} and not list(config_dir.iterdir())
    before = branding.published(catalog, config)["qwen4"]
    naming.configure(catalog, config, config_dir, change)
    assert "✈️ My Q" in clients["harness"].read_text() and clients["harness"].read_text().startswith("# keep")
    assert json.loads(clients["pi"].read_bytes())["providers"]["tarmac"]["models"][0]["maxTokens"] == 8192
    assert branding.aliases(catalog, config)[before] == model
    assert branding.aliases(catalog, config)["Old title"] == model
    naming.configure(catalog, config, config_dir, Naming(rollback=True))
    assert branding.aliases(catalog, config)["✈️ My Q"] == model
    assert originals == {p: p.read_bytes() for p in originals}

