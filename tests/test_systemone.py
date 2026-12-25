from pathlib import Path
from unittest.mock import AsyncMock

import httpx
import pytest

from tarmac.config import load_model_catalog, load_tarmac_config
from tarmac.core import external
from tarmac.core.external import ExternalServiceStatus, probe_external_engines
from tarmac.core.process_probe import Process, ProcessSnapshot
from tarmac.gateway import systemone
from tarmac.gateway.app import create_app
from tarmac.models import (
    Modality,
    ModelCatalog,
    ModelSpec,
    ProcessStatus,
    ResidencyTier,
)
from tarmac.registry import branding, connect


def _laya_spec() -> ModelSpec:
    return ModelSpec(
        id="laya-mlx-systemone",
        name="Laya System-One 决策核 · MLX FP16 · Laya",
        modality=Modality.DECISION,
        engine="laya_mlx",
        path=Path("~/.local/share/laya-jev/models"),
        est_ram_gb=0.95,
        tier=ResidencyTier.MICRO,
        idle_ttl_sec=600,
        policy="pinned_coop",
        allocation="pinned_coop",
        quantization="FP16",
        requires_external_ssd=False,
        tags=["decision", "router", "jev"],
        engine_config={
            "base_url": "http://127.0.0.1:18088",
            "launchd_label": "local.tarmac.laya-jev",
            "models": ["laya-multilingual-mlx", "laya-typed-decisions-mlx"],
        },
    )


def test_process_probe_identifies_laya_mlx_server():
    proc = Process(
        pid=4242,
        parent=1,
        group=4242,
        command="/Users/example/.local/share/uv/tools/laya-mlx/bin/python /Users/example/.local/share/laya-jev/server.py",
    )
    assert proc.engine == "Laya-MLX"
    described = proc.describe(0.05)
    assert described.name == "Laya-MLX"
    assert described.process_name == "python"
    assert described.cmdline_summary == "python server.py"


@pytest.mark.parametrize(
    ("loaded_models", "expected_residency", "expected_loaded"),
    [
        ([], "idle", []),
        (["multilingual"], "loaded", ["laya-multilingual-mlx"]),
        (["multilingual", "typed-decisions"], "loaded", ["laya-multilingual-mlx", "laya-typed-decisions-mlx"]),
    ],
)
async def test_external_probe_recognizes_laya_mlx_as_cooperative(
    monkeypatch, transport, loaded_models, expected_residency, expected_loaded,
):
    monkeypatch.setattr(external, "LEGACY_PORTS", {18088: "Laya-MLX"})
    snapshot = ProcessSnapshot(
        {18088: ProcessStatus("Laya-MLX", 5150, "python", "python server.py", 0.045)},
        [],
    )
    monkeypatch.setattr(external, "process_snapshot", lambda ports: snapshot)

    class Writer:
        def close(self):
            pass

        async def wait_closed(self):
            pass

    async def fake_open(host, port):
        assert (host, port) == ("127.0.0.1", 18088)
        return None, Writer()

    monkeypatch.setattr(external.asyncio, "open_connection", fake_open)

    async def upstream(request):
        assert request.url.port == 18088 and request.url.path == "/status"
        return httpx.Response(200, json={
            "ok": True,
            "ready": True,
            "engine": "laya-mlx",
            "port": 18088,
            "loaded_models": loaded_models,
            "models": ["laya-multilingual-mlx", "laya-typed-decisions-mlx"],
        })

    calls = transport(upstream)
    results = await probe_external_engines()
    assert len(calls) == 1
    assert results == [
        ExternalServiceStatus(
            name="Laya-MLX",
            port=18088,
            listening=True,
            residency=expected_residency,
            models=["laya-multilingual-mlx", "laya-typed-decisions-mlx"],
            auth_required=False,
            pid=5150,
            process_name="python",
            cmdline_summary="python server.py",
            footprint_gb=0.045,
            loaded_models=expected_loaded,
            category="cooperative",
        ),
    ]


async def test_systemone_proxy_forwards_records_activity_and_preserves_loaded_llm(
    config, catalog, registry, guard, memory, transport, monkeypatch,
):
    full_catalog = ModelCatalog(models=[*catalog.models, _laya_spec()])
    app = create_app(config, full_catalog, registry, lambda: memory, guard, start_worker=False)
    monkeypatch.setattr(app.state.scheduler, "external_services", AsyncMock(return_value=[]))
    await app.state.jobs.init()

    async def upstream(request):
        assert request.method == "POST"
        assert str(request.url) in {
            "http://127.0.0.1:18088/v1/systemone",
            "http://127.0.0.1:18088/v1/systemone/batch",
        }
        assert "authorization" not in request.headers
        return httpx.Response(
            200,
            json={
                "model": "laya-multilingual-mlx",
                "answers": {
                    "call_t1": {"type": "noul", "noul": 0.18},
                    "result_t1": {"type": "noul", "noul": 0.12},
                },
                "usage": {"input_tokens": 96, "output_tokens": 0},
            },
            headers={"Server-Timing": "inference;dur=34.20", "X-Inference-Time-Ms": "34.20"},
        )

    payload = {
        "model": "jev-latest",
        "state": {"goal": "SECRET_GOAL_TEXT", "history": [{"i": 0, "role": "user", "text": "hi"}]},
        "questions": {
            "call_t1": {"type": "noul", "question": "Keep call_t1?"},
            "result_t1": {"type": "noul", "question": "Keep result_t1?"},
        },
    }

    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    calls = transport(upstream)
    async with client:
        assert (await client.post("/api/models/warm-a/load")).is_success
        res = await client.post(
            "/v1/systemone",
            json=payload,
            headers={"Authorization": "Bearer local-tarmac-jev"},
        )
        assert res.status_code == 200
        assert res.json()["answers"]["call_t1"]["noul"] == pytest.approx(0.18)
        assert res.headers["x-inference-time-ms"] == "34.20"
        assert res.headers["x-tarmac-source"] == "pi-fast-jev"
        assert float(res.headers["x-tarmac-duration-ms"]) >= 0

        # Active LLM remains untouched in the scheduler.
        assert "warm-a" in app.state.scheduler._slots

        activity = (await client.get("/api/activity")).json()
        assert activity["active"] == []
        recent = activity["recent"][0]
        assert recent["source"] == "pi-fast-jev"
        assert recent["model_id"] == "laya-mlx-systemone"
        assert recent["operation"] == "上下文瘦身"
        assert recent["state"] == "ended"
        assert recent["duration_ms"] >= 0
        assert "fast-jev · 2 项决策" in recent["title"]
        assert "SECRET_GOAL_TEXT" not in str(activity)

        # Explicit X-Tarmac-Source override is recorded cleanly.
        res2 = await client.post(
            "/v1/systemone/batch",
            json={"requests": [payload]},
            headers={"X-Tarmac-Source": "orca-pi"},
        )
        assert res2.status_code == 200
        recent2 = (await client.get("/api/activity")).json()["recent"][0]
        assert recent2["source"] == "orca-pi"
        assert recent2["operation"] == "System-One 批量决策"
        assert len(calls) == 2


async def test_systemone_kickstarts_launchd_on_connect_error(
    config, catalog, registry, guard, memory, transport, monkeypatch,
):
    full_catalog = ModelCatalog(models=[*catalog.models, _laya_spec()])
    app = create_app(config, full_catalog, registry, lambda: memory, guard, start_worker=False)
    await app.state.jobs.init()

    kickstarted = False

    async def fake_kickstart(label):
        nonlocal kickstarted
        assert label == "local.tarmac.laya-jev"
        kickstarted = True
        return True

    monkeypatch.setattr(systemone, "_kickstart_launchd", fake_kickstart)
    monkeypatch.setattr(systemone, "READY_POLL_INTERVAL", 0.01)

    async def upstream(request):
        if request.url.path == "/health":
            if not kickstarted:
                raise httpx.ConnectError("connection refused")
            return httpx.Response(200, json={"status": "ok"})
        if not kickstarted:
            raise httpx.ConnectError("connection refused")
        return httpx.Response(200, json={"model": "laya-multilingual-mlx", "answers": {"call_t1": {"type": "noul", "noul": 0.9}}})

    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    transport(upstream)
    async with client:
        res = await client.post("/v1/systemone", json={"state": {}, "questions": {"call_t1": {"type": "noul"}}})
        assert res.status_code == 200
        assert kickstarted is True
        assert res.json()["answers"]["call_t1"]["noul"] == pytest.approx(0.9)


async def test_systemone_returns_503_when_unreachable_and_400_on_bad_json(
    config, catalog, registry, guard, memory, transport, monkeypatch,
):
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    await app.state.jobs.init()
    monkeypatch.setattr(systemone, "_kickstart_launchd", AsyncMock(return_value=False))

    async def upstream(request):
        raise httpx.ConnectError("connection refused")

    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    transport(upstream)
    async with client:
        bad = await client.post("/v1/systemone", content=b"not-json", headers={"content-type": "application/json"})
        assert bad.status_code == 400

        unavailable = await client.post("/v1/systemone", json={"state": {}, "questions": {}})
        assert unavailable.status_code == 503
        assert "18088" in unavailable.json()["error"]["message"]
        recent = (await client.get("/api/activity")).json()["recent"][0]
        assert recent["state"] == "failed"


async def test_decision_model_catalog_isolation_and_branding(config, catalog, registry, guard, memory):
    repo_catalog = load_model_catalog(Path(__file__).resolve().parents[1] / "config/models.yaml")
    laya = next(m for m in repo_catalog.models if m.id == "laya-mlx-systemone")
    assert laya.modality == Modality.DECISION
    assert laya.tier == ResidencyTier.MICRO
    assert laya.est_ram_gb == pytest.approx(0.95)
    assert laya.requires_external_ssd is False
    assert "laya-mlx-systemone" not in {m["id"] for m in connect._pi_entries(repo_catalog)["providers"]["models"]}

    cfg = load_tarmac_config(Path(__file__).resolve().parents[1] / "config/tarmac.yaml")
    published_name = branding.published(repo_catalog, cfg)["laya-mlx-systemone"]
    assert "Laya System-One 决策核" in published_name
    assert published_name.count("FP16") == 1
    assert "laya_mlx" not in published_name

    app = create_app(config, ModelCatalog(models=[*catalog.models, laya]), registry, lambda: memory, guard, start_worker=False)
    await app.state.jobs.init()
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    ) as client:
        v1_ids = {item["id"] for item in (await client.get("/v1/models")).json()["data"]}
        assert "laya-mlx-systemone" not in v1_ids

        api_models = {item["id"]: item for item in (await client.get("/api/models")).json()["data"]}
        assert "laya-mlx-systemone" in api_models
        assert api_models["laya-mlx-systemone"]["modality"] == "decision"
        assert api_models["laya-mlx-systemone"]["over_budget"] is False
