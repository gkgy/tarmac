import asyncio
import json

import httpx
import pytest
from mcp.shared.memory import create_connected_server_and_client_session

from tarmac.gateway.app import create_app
from tarmac.mcp import server as mcp_server
from tarmac.models import InvokeResult

TOOL_NAMES = {
    "tarmac_configure_naming", "tarmac_scan_models", "tarmac_onboard_models", "tarmac_manage_runway", "tarmac_set_model_policy", "tarmac_connect_agent",
    "tarmac_status", "tarmac_list_models", "tarmac_chat", "tarmac_generate_image",
    "tarmac_transcribe", "tarmac_speak", "tarmac_generate_video", "tarmac_ocr",
    "tarmac_job_status", "tarmac_evict_memory", "tarmac_doctor", "tarmac_upgrade_plan",
}


async def call(client, name, **kwargs):
    result = await client.call_tool(name, kwargs)
    assert not result.isError, result.content
    return result.structuredContent


async def test_mcp_direct_inference_async_queue_and_shutdown(config, catalog, registry, mock, memory, guard, monkeypatch):
    config.shared_gateway = False  # Explicit standalone installation.
    initial_db = config.database.path
    target = "/Volumes/External SSD/output.wav"
    original = mock.invoke

    async def mock_invoke(model, request, *, progress=None):
        if model.id == "speech":
            return InvokeResult(data={"audio": b"sample", "media_type": "audio/wav", "path": target})
        return await original(model, request, progress=progress)

    monkeypatch.setattr(mock, "invoke", mock_invoke)
    monkeypatch.setattr(mcp_server, "load_tarmac_config", lambda: config)
    monkeypatch.setattr(mcp_server, "load_model_catalog", lambda: catalog)
    apps = []

    def factory(config, catalog):
        app = create_app(config, catalog, registry, lambda: memory, guard)
        apps.append(app)
        return app

    monkeypatch.setattr(mcp_server, "create_app", factory)
    server = mcp_server.build_server(direct=True)
    async with create_connected_server_and_client_session(server) as client:
        listed = (await client.list_tools()).tools
        assert {item.name for item in listed} == TOOL_NAMES
        assert all(item.description and "ctx" not in item.inputSchema.get("properties", {}) for item in listed)
        status = await call(client, "tarmac_status")
        assert status["memory"]["total_gb"] == 64 and status["queued_jobs_count"] == 0
        report = await call(client, "tarmac_doctor")
        assert len(report["engines"]) == 10 and "engine_config" not in json.dumps(report)
        upgrade = await call(client, "tarmac_upgrade_plan", engine="strata")
        assert upgrade["plans"][0]["strategy"] == "app_manual"
        models = await call(client, "tarmac_list_models", modality="ocr")
        assert [m["id"] for m in models["data"]] == ["ocr"]
        chat = await call(client, "tarmac_chat", model="warm-a", prompt="Hi", temperature=0)
        assert chat["choices"][0]["message"]["content"] == "Mock response from warm-a"
        assert mock.invocation_log[-1].payload["temperature"] == 0
        status = await call(client, "tarmac_status")
        assert all("engine_config" not in s["model"] for s in status["scheduler"]["loaded_slots"])
        error = await client.call_tool("tarmac_chat", {"model": "warm-a", "prompt": "Hi", "messages": [{}]})
        assert error.isError
        assert (await call(client, "tarmac_generate_image", model="exclusive", prompt="Hi"))["data"]
        assert (await call(client, "tarmac_transcribe", model="micro", path="/source.wav"))["text"]
        assert (await call(client, "tarmac_speak", model="speech", text="Hi")) == {
            "path": target, "media_type": "audio/wav", "bytes": 6,
        }
        assert (await call(client, "tarmac_ocr", model="ocr", path="/test.png"))["text"] == "Mock OCR"
        submitted = await call(client, "tarmac_generate_video", model="video", prompt="Moving clouds")
        assert submitted["status"] == "queued"
        async with asyncio.timeout(5):
            while True:
                job = await call(client, "tarmac_job_status", job_id=submitted["job_id"])
                if job["status"] in {"completed", "failed"}:
                    break
                await asyncio.sleep(0.02)
        assert job["status"] == "completed" and job["progress"] == 1
        assert job["payload"] == {"prompt": "Moving clouds", "seconds": 5, "steps": 6}
        assert (await call(client, "tarmac_evict_memory", model_id="video"))["unloaded"]
        assert "micro" in (await call(client, "tarmac_evict_memory", include_micro=True))["evicted"]
        assert (await call(client, "tarmac_chat", model="warm-b", messages=[{"role": "user", "content": "Hi"}]))
    assert not initial_db.exists() and config.database.path.exists()
    assert apps[0].state.scheduler.status()["loaded_slots"] == []


async def test_mcp_http_uses_origin_without_proxy_and_surfaces_errors(monkeypatch):
    calls = []

    def handle(request):
        calls.append(request)
        if request.url.path == "/api/models":
            return httpx.Response(200, json={"data": []})
        assert request.url.path == "/v1/ocr"
        assert json.loads(request.content) == {"model": "missing", "path": "/test.png"}
        return httpx.Response(404, json={"error": {"message": "Unknown model: missing"}})

    original = httpx.AsyncClient

    def client(**kwargs):
        assert kwargs.pop("trust_env") is False and kwargs.pop("transport") is None
        return original(transport=httpx.MockTransport(handle), trust_env=False, **kwargs)

    monkeypatch.setattr(httpx, "AsyncClient", client)
    monkeypatch.setenv("TARMAC_BASE_URL", "http://127.0.0.1:19192")
    async with create_connected_server_and_client_session(mcp_server.build_server()) as session:
        assert await call(session, "tarmac_list_models", modality="vlm") == {"data": []}
        result = await session.call_tool("tarmac_ocr", {"model": "missing", "path": "/test.png"})
        assert result.isError and "Unknown model: missing" in result.content[0].text
    assert [req.url.port for req in calls] == [19192, 19192]
    assert calls[0].url.params["modality"] == "vlm"


@pytest.mark.parametrize("origin", ["ftp://host", "http://user:pass@localhost:19000", "http://localhost/v1"])
def test_mcp_rejects_credentialed_or_non_origin_urls(origin):
    with pytest.raises(ValueError, match="HTTP origin"):
        mcp_server._origin(origin)
