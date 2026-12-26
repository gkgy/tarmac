import httpx
import pytest
from fastapi.testclient import TestClient

from tarmac.core import splash_control
from tarmac.core.scheduler import (
    AdapterBusyError,
    DrainTimeoutError,
    ModelBusyError,
)
from tarmac.core.upgrades import UpgradeError
from tarmac.gateway.app import create_app


@pytest.fixture
def gateway(config, catalog, registry, memory, guard):
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    with TestClient(app) as client:
        yield app, client


@pytest.mark.parametrize(
    ("exc_factory", "expected_type", "expected_retry_after", "endpoint", "payload"),
    [
        (
            lambda: ModelBusyError("Engine maintenance in progress: mock"),
            "ModelBusyError",
            "5",
            "/v1/chat/completions",
            {"model": "warm-a", "messages": [{"role": "user", "content": "hi"}]},
        ),
        (
            lambda: AdapterBusyError("video: upstream busy (HTTP 409)"),
            "AdapterBusyError",
            "5",
            "/api/invoke",
            {"model_id": "video", "payload": {"prompt": "clouds"}},
        ),
        (
            lambda: DrainTimeoutError("Timed out draining warm-a"),
            "DrainTimeoutError",
            "15",
            "/api/models/exclusive/load",
            None,
        ),
        (
            lambda: ModelBusyError("Slot busy"),
            "ModelBusyError",
            "5",
            "/v1/images/generations",
            {"model": "exclusive", "prompt": "forest"},
        ),
        (
            lambda: AdapterBusyError("Speech engine busy"),
            "AdapterBusyError",
            "5",
            "/v1/audio/speech",
            {"model": "speech", "input": "hello"},
        ),
        (
            lambda: ModelBusyError("OCR slot busy"),
            "ModelBusyError",
            "5",
            "/v1/ocr",
            {"model": "ocr", "path": "/sample.png"},
        ),
        (
            lambda: ModelBusyError("ASR slot busy"),
            "ModelBusyError",
            "5",
            "/v1/audio/transcriptions",
            {"model": "micro", "path": "/sample.wav"},
        ),
    ],
)
def test_retryable_409_exceptions_include_retry_after_and_preserve_json_body(
    gateway, monkeypatch, exc_factory, expected_type, expected_retry_after, endpoint, payload,
):
    app, client = gateway
    err = exc_factory()

    async def fail(*args, **kwargs):
        raise err

    if endpoint.endswith("/load"):
        monkeypatch.setattr(app.state.scheduler, "acquire", fail)
    else:
        monkeypatch.setattr(app.state.scheduler, "invoke", fail)

    response = client.post(endpoint, json=payload) if payload is not None else client.post(endpoint)
    assert response.status_code == 409
    retry_after = response.headers.get("retry-after")
    assert retry_after == expected_retry_after
    assert retry_after.isdigit() and 1 <= int(retry_after) <= 60
    assert response.json() == {"error": {"message": str(err), "type": expected_type}}


@pytest.mark.parametrize(
    ("exc_factory", "expected_retry_after"),
    [
        (lambda: ModelBusyError("busy", retry_after=8), "8"),
        (lambda: AdapterBusyError("busy", upstream_status=409, retry_after=12), "12"),
        (lambda: DrainTimeoutError("draining", retry_after=25), "25"),
        (lambda: ModelBusyError("fractional", retry_after=2.2), "3"),
        (lambda: DrainTimeoutError("too large", retry_after=120), "60"),
        (lambda: ModelBusyError("zero", retry_after=0), "0"),
        (lambda: ModelBusyError("negative", retry_after=-5), "5"),
        (lambda: DrainTimeoutError("nan", retry_after=float("nan")), "15"),
        (lambda: ModelBusyError("bool", retry_after=True), "5"),
    ],
)
def test_retry_after_override_and_clamping(gateway, monkeypatch, exc_factory, expected_retry_after):
    app, client = gateway

    async def fail(*args, **kwargs):
        raise exc_factory()

    monkeypatch.setattr(app.state.scheduler, "invoke", fail)
    response = client.post("/api/invoke", json={"model_id": "warm-a", "payload": {}})
    assert response.status_code == 409
    assert response.headers.get("retry-after") == expected_retry_after


async def test_chat_stream_409_before_handshake_includes_retry_after(
    config, catalog, registry, memory, guard,
):
    config.memory.drain_timeout_sec = 0.05
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    scheduler = app.state.scheduler
    chat_url = "/v1/chat/completions"

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app),
        base_url="http://127.0.0.1:19000",
        trust_env=False,
    ) as client:
        # Scenario A: active lease on warm-a blocks eviction when loading warm-c/exclusive -> DrainTimeoutError
        async with scheduler.lease("warm-a"):
            # Requesting a model that cannot fit alongside warm-a (20 GiB + 28 GiB > 40 GiB soft/hard)
            # forces eviction of warm-a; here warm-b (14) + warm-a (20) fits soft (40), so set soft budget lower.
            scheduler.config = scheduler.config.model_copy(update={"soft_budget_gb": 25})
            response = await client.post(
                chat_url,
                json={"model": "warm-b", "messages": [{"role": "user", "content": "hi"}], "stream": True},
            )
            assert response.status_code == 409
            assert response.headers.get("retry-after") == "15"
            body = response.json()
            assert body["error"]["type"] == "DrainTimeoutError"
            assert "warm-a" in body["error"]["message"]

        # Scenario B: engine maintenance active -> ModelBusyError before stream starts
        scheduler._maintenance_engines.add("mock")
        try:
            response = await client.post(
                chat_url,
                json={"model": "warm-a", "messages": [{"role": "user", "content": "hi"}], "stream": True},
            )
            assert response.status_code == 409
            assert response.headers.get("retry-after") == "5"
            body = response.json()
            assert body["error"]["type"] == "ModelBusyError"
            assert "maintenance" in body["error"]["message"].lower()
        finally:
            scheduler._maintenance_engines.discard("mock")


async def test_upgrade_drain_and_splash_busy_409_include_retry_after(
    config, catalog, registry, memory, guard, monkeypatch, tmp_path,
):
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app),
        base_url="http://127.0.0.1:19000",
        trust_env=False,
    ) as client:
        async def raise_drain(*args, **kwargs):
            raise DrainTimeoutError("Timed out draining warm-a")

        monkeypatch.setattr("tarmac.gateway.app.apply_upgrade", raise_drain)
        response = await client.post(
            "/api/engines/upgrades/apply",
            json={"engine": "llama_cpp", "dry_run": False},
        )
        assert response.status_code == 409
        assert response.headers.get("retry-after") == "15"
        assert response.json() == {"detail": "Loaded models could not drain for engine maintenance"}

        async def raise_busy(*args, **kwargs):
            raise ModelBusyError("Engine maintenance already in progress", retry_after=7)

        monkeypatch.setattr("tarmac.gateway.app.apply_upgrade", raise_busy)
        response = await client.post(
            "/api/engines/upgrades/apply",
            json={"engine": "llama_cpp", "dry_run": False},
        )
        assert response.status_code == 409
        assert response.headers.get("retry-after") == "7"

        # Splash idle policy busy -> 409 with Retry-After
        splash_model = catalog.models[0].model_copy(
            update={
                "id": "attached-splash",
                "engine": "splash",
                "engine_config": {
                    "base_url": "http://127.0.0.1:8000",
                    "managed": False,
                    "api_key_file": str(tmp_path / "settings.json"),
                },
            }
        )
        catalog.models.append(splash_model)

        def raise_splash_busy(key_file, minutes):
            raise splash_control.PolicyError("busy")

        monkeypatch.setattr(splash_control, "apply", raise_splash_busy)
        response = await client.post("/api/splash/idle", json={"minutes": 10})
        assert response.status_code == 409
        assert response.headers.get("retry-after") == "5"
        assert response.json() == {"detail": "busy"}


async def test_non_retryable_409_and_non_409_errors_omit_retry_after(
    config, catalog, registry, memory, guard, mock, monkeypatch, tmp_path,
):
    monkeypatch.setenv("TARMAC_CONFIG_DIR", str(tmp_path / "config"))
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app),
        base_url="http://127.0.0.1:19000",
        trust_env=False,
    ) as client:
        # 1) Non-retryable 409: UpgradeError without outcome (refused)
        async def raise_refused(*args, **kwargs):
            raise UpgradeError("Install updates from the official DMG")

        monkeypatch.setattr("tarmac.gateway.app.apply_upgrade", raise_refused)
        refused = await client.post(
            "/api/engines/upgrades/apply",
            json={"engine": "llama_cpp", "dry_run": False},
        )
        assert refused.status_code == 409
        assert "retry-after" not in refused.headers

        # 2) Non-retryable 409: UpgradeError with outcome (failed / rolled_back)
        async def raise_rolled_back(*args, **kwargs):
            raise UpgradeError("Smoke check failed", outcome="rolled_back")

        monkeypatch.setattr("tarmac.gateway.app.apply_upgrade", raise_rolled_back)
        failed = await client.post(
            "/api/engines/upgrades/apply",
            json={"engine": "llama_cpp", "dry_run": False},
        )
        assert failed.status_code == 409
        assert failed.json() == {"detail": "Smoke check failed", "outcome": "rolled_back"}
        assert "retry-after" not in failed.headers

        # 3) Non-retryable 409: corrupt upgrade history
        history_path = config.database.path.with_name("upgrade-history.json")
        history_path.write_text("not json", encoding="utf-8")
        history = await client.get("/api/engines/upgrades/history")
        assert history.status_code == 409
        assert "retry-after" not in history.headers

        # 4) Non-retryable 409: changing policy on a loaded model
        loaded = await client.post("/api/models/warm-a/load")
        assert loaded.status_code == 200
        policy_conflict = await client.post(
            "/api/onboard/policy",
            json={"model_id": "warm-a", "policy": "background"},
        )
        assert policy_conflict.status_code == 409
        assert "retry-after" not in policy_conflict.headers

        # 5) Non-409 errors omit Retry-After (404, 503, 502)
        not_found = await client.post("/api/models/missing/load")
        assert not_found.status_code == 404
        assert "retry-after" not in not_found.headers

        guard.mounted = False
        unavailable = await client.post("/api/models/warm-b/load")
        assert unavailable.status_code == 503
        assert "retry-after" not in unavailable.headers
        guard.mounted = True

        mock.failure_mode = "invoke"
        bad_gateway = await client.post("/v1/audio/speech", json={"model": "speech", "input": "hi"})
        assert bad_gateway.status_code == 502
        assert "retry-after" not in bad_gateway.headers
