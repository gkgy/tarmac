import json

import pytest
from fastapi.testclient import TestClient

from tarmac.config import load_model_catalog, load_tarmac_config
from tarmac.gateway.app import create_app
from tarmac.models import ExternalServiceStatus
from tarmac.registry import branding
from tarmac.registry.onboard import discover


def fixture_sources(home):
    def put(path, data):
        target = home / path
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(data if isinstance(data, bytes) else json.dumps(data).encode())
    digest = "a" * 64
    put(".ollama/models/manifests/registry.ollama.ai/library/tarmac-fixture/latest", {"layers": [{"digest": "sha256:" + digest}]})
    put(".ollama/models/blobs/sha256-" + digest, b"weights")
    put(".lmstudio/models/org/tarmac-fixture/model-Q8_0.gguf", b"lm")
    for n in range(1, 3):
        put(f"Models/tarmac-fixture-Q4_K_M-{n:05}-of-00002.gguf", b"gguf")
    put(".cache/huggingface/hub/models--org--tarmac-fixture/snapshots/abc/config.json",
        {"model_type": "vlm", "quantization": {"bits": 4}, "vision_config": {}})
    put(".cache/huggingface/hub/models--org--tarmac-fixture/snapshots/abc/model.safetensors", b"hf")
    put(".splash/models/.resolved/test/model.json", {"family": "tarmac-fixture-splash", "files": {"model.gguf": {}}})
    put(".splash/models/.resolved/test/model.gguf", b"splash")
    put("Models/Strata/tarmac-fixture-tiny.strata", b"strata")
    put("Models/Strata/large.strata", b"large")
    with (home / "Models/Strata/large.strata").open("ab") as stream:
        stream.truncate(4 * 1024**3)


def test_six_sources_and_residency(tmp_path, monkeypatch):
    fixture_sources(tmp_path)
    monkeypatch.setattr("tarmac.core.process_probe.declared_engine_ports", dict)
    monkeypatch.setattr("tarmac.core.external.probe_targets", lambda _: ({8000: "Splash", 18084: "Strata"}, {}))
    monkeypatch.setattr("tarmac.core.process_probe.process_snapshot", lambda *args: object())
    async def observe(client, port, name, owners, key):
        names = ["tarmac-fixture-splash"] if port == 8000 else ["tarmac-fixture-tiny", "large"]
        return ExternalServiceStatus(name, port, True, "loaded", names, pid=123)
    monkeypatch.setattr("tarmac.core.external._probe_port", observe)
    monkeypatch.setattr("tarmac.registry.onboard.local_api", lambda *args: {})
    result = discover(home=tmp_path, volumes=[])
    by_source = {i["source"]: i for i in result["candidates"]}
    assert set(by_source) == set(result["sources"]) and len(result["sources"]) == 6
    assert by_source["splash"]["allocation"] == "coop_active"
    assert by_source["huggingface"]["quantization"] == "4bit"
    assert by_source["huggingface"]["modality"] == "vlm"
    assert by_source["gguf"]["bytes"] == 8
    by_name = {i["name"]: i for i in result["candidates"]}
    assert by_name["tarmac-fixture-tiny"]["policy"] == "pinned_coop"
    assert by_name["large"]["policy"] == "interactive"
    assert discover(home=tmp_path, volumes=[], live=False, sources=["splash"])["candidates"][0]["allocation"] == "on_demand"


def test_merge_replace_policy_and_branding(tmp_path, monkeypatch):
    monkeypatch.setenv("TARMAC_CONFIG_DIR", str(tmp_path / "cfg"))
    home = tmp_path / "home"
    fixture_sources(home)
    monkeypatch.setenv("HOME", str(home))
    app = create_app(load_tarmac_config(), load_model_catalog(), start_worker=False)
    with TestClient(app, base_url="http://127.0.0.1", client=("127.0.0.1", 1234)) as client:
        def post(path, data):
            response = client.post("/api/onboard/" + path, json=data)
            assert response.is_success, response.text
            return response.json()
        args = {"sources": ["gguf"], "extra_paths": [str(home / "Models")]}
        found = post("scan", args)
        model = next(i for i in found["candidates"] if i["name"].startswith("tarmac-fixture"))
        args["ids"] = [model["id"]]
        assert post("apply", args | {"dry_run": True})["added"] == args["ids"]
        assert not load_model_catalog().models
        assert post("apply", args)["added"] == args["ids"]
        post("policy", {"model_id": model["id"], "policy": "background"})
        assert not post("apply", args)["added"]
        assert load_model_catalog().models[0].policy == "background"
        for style in branding.STYLES:
            post("branding", {"style": style})
            m = client.get("/v1/models").json()["data"][0]
            assert m["provider"] == m["owned_by"] == "Tarmac" and m["name"] == m["display_name"]
            assert branding.label(load_model_catalog().models[0], style) == m["name"]
        post("policy", {"soft_budget_gb": 6, "hard_budget_gb": 9})
        assert load_tarmac_config().memory.hard_budget_gb == 9
        assert post("apply", args | {"mode": "replace", "ids": []})["count"] == 0


@pytest.mark.parametrize("style", branding.STYLES)
def test_brand_aliases_across_modalities(style, config, catalog, registry, memory, guard):
    config.branding_style = style
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    with TestClient(app) as client:
        choices = {m["id"]: m["display_name"] for m in client.get("/v1/models").json()["data"]}
        for key, endpoint, args in [("warm-a", "chat/completions", {"messages": [{"role": "user", "content": "hi"}]}),
                ("speech", "audio/speech", {"input": "hi"}), ("micro", "audio/transcriptions", {"path": "/test"}),
                ("ocr", "ocr", {"path": "/test"}), ("exclusive", "images/generations", {"prompt": "tower"})]:
            response = client.post("/v1/" + endpoint, json={"model": choices[key], **args})
            assert response.is_success, response.text[:160]

