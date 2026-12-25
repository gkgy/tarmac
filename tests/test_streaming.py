import asyncio
import json

import httpx
import pytest
from starlette.requests import ClientDisconnect

from tarmac.adapters._chat import ChatAdapter, ChatServer
from tarmac.adapters.registry import AdapterRegistry
from tarmac.gateway.app import create_app
from tarmac.models import InvokeRequest

CHAT = "/v1/chat/completions"
MODEL = "warm-a"
CALL = {"model": MODEL, "messages": [{"role": "user", "content": "Hello"}]}
TOOLS = [{"type": "function", "function": {"name": "weather", "parameters": {"type": "object"}}}]
TOOL = {"id": "call_weather", "type": "function", "function": {"name": "weather", "arguments": "{}"}}
DELTA = b'data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_weather"}]}}]}\r\n\r\n'
DONE = b"data: [DONE]\r\n\r\n"


class ChatStub(ChatAdapter):
    name = "mock"

    async def start(self, model):
        self._servers[model.id] = ChatServer("http://127.0.0.1:19177", "engine-alias")

    def headers(self, model, server):
        return {"Authorization": "Bearer TEST_UPSTREAM_TOKEN"}


class ByteStream(httpx.AsyncByteStream):
    def __init__(self, *chunks, pause=False, fail=False):
        self.chunks = chunks
        self.pause = pause
        self.fail = fail
        self.closed = False

    async def __aiter__(self):
        for chunk in self.chunks:
            yield chunk
        if self.pause:
            await asyncio.Event().wait()
        if self.fail:
            raise httpx.ReadError("upstream body interrupted")

    async def aclose(self):
        await asyncio.sleep(0)
        self.closed = True


@pytest.fixture
def chat_gateway(config, catalog, guard, memory):
    registry = AdapterRegistry()
    registry.register(ChatStub(config.storage))
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    return app, client


def active_leases(app):
    return app.state.scheduler.status()["loaded_slots"][0]["active_requests"]


async def test_mock_chat_stream(config, catalog, registry, guard, memory, mock):
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    ) as client:
        response = await client.post(CHAT, json={**CALL, "stream": True, "tools": TOOLS, "tool_choice": "auto"})
        assert response.status_code == 200
        assert response.headers["content-type"].startswith("text/event-stream")
        assert response.headers["cache-control"] == "no-store"
        assert response.headers["x-accel-buffering"] == "no"
        assert '"delta"' in response.text and "Mock response from warm-a" in response.text
        assert response.text.endswith("data: [DONE]\n\n")
        assert mock.invocation_log[-1].payload["tools"] == TOOLS
        assert active_leases(app) == 0
        assert (await client.post(CHAT, json={**CALL, "model": "warm-b", "stream": True})).status_code == 200
        assert (await client.post(CHAT, json={**CALL, "model": "unknown", "stream": True})).status_code == 404
        assert (await client.post(CHAT, json={**CALL, "model": "speech", "stream": True})).status_code == 400


async def test_chat_stream_preserves_frames_and_tools(chat_gateway, transport):
    app, client = chat_gateway
    usage = b'data: {"choices":[],"usage":{"completion_tokens":2}}\r\n\r\n'
    stream = ByteStream(DELTA[:21], DELTA[21:] + usage + DONE[:9], DONE[9:] + b"ignored", pause=True)
    echo = {"choices": [{"message": {"role": "assistant", "tool_calls": [TOOL]}, "finish_reason": "tool_calls"}]}

    async def upstream(request):
        assert active_leases(app) == 1
        assert request.method == "POST" and request.url.path == CHAT
        assert request.headers["authorization"] == "Bearer TEST_UPSTREAM_TOKEN"
        if json.loads(request.content)["stream"]:
            return httpx.Response(200, headers={"Content-Type": "text/event-stream"}, stream=stream)
        return httpx.Response(200, json=echo)

    calls = transport(upstream)
    payload = {
        **CALL, "tools": TOOLS, "tool_choice": "auto", "parallel_tool_calls": False,
        "response_format": {"type": "json_object"}, "stream_options": {"include_usage": True},
        "temperature": 0.4, "max_tokens": 12, "max_completion_tokens": 12,
    }
    async with client, asyncio.timeout(2):
        response = await client.post(CHAT, json=payload | {"stream": True})
        assert response.status_code == 200
        assert response.content == DELTA + usage + DONE
        assert stream.closed and active_leases(app) == 0
        response = await client.post(CHAT, json=payload | {"stream": False})
        assert response.json() == echo
    assert [json.loads(req.content) for req in calls] == [
        payload | {"model": "engine-alias", "stream": mode} for mode in (True, False)
    ]


@pytest.mark.parametrize("mode", ["http-error", "connection-error", "unexpected-content-type"])
async def test_chat_stream_failed_handshake_is_502(chat_gateway, transport, mode):
    app, client = chat_gateway
    stream = ByteStream(b"private upstream body", pause=True)

    async def upstream(request):
        if mode == "connection-error":
            raise httpx.ConnectError("TEST_UPSTREAM_TOKEN")
        return httpx.Response(
            401 if mode == "http-error" else 200, headers={"Content-Type": "application/json"}, stream=stream,
        )

    transport(upstream)
    async with client:
        response = await client.post(CHAT, json={**CALL, "stream": True})
    assert response.status_code == 502
    assert response.json()["error"]["type"] == "AdapterOperationError"
    assert "TEST_UPSTREAM_TOKEN" not in response.text and "private upstream body" not in response.text
    assert mode == "connection-error" or stream.closed
    assert active_leases(app) == 0


@pytest.mark.parametrize("where", ["handshake", "read", "backpressure", "send-failed"])
async def test_chat_stream_disconnect_releases_lease(chat_gateway, transport, where):
    app, client = chat_gateway
    await client.aclose()
    stream = ByteStream(DELTA, pause=True)
    disconnect = asyncio.Event()
    handshake_closed = asyncio.Event()

    async def upstream(request):
        if where == "handshake":
            assert active_leases(app) == 1
            disconnect.set()
            try:
                await asyncio.Event().wait()
            finally:
                handshake_closed.set()
        return httpx.Response(200, headers={"Content-Type": "text/event-stream"}, stream=stream)

    transport(upstream)
    scope = {
        "type": "http", "asgi": {"version": "3.0", "spec_version": "2.4" if where == "send-failed" else "2.3"},
        "http_version": "1.1", "method": "POST", "scheme": "http", "server": ("127.0.0.1", 19000),
        "client": ("127.0.0.1", 5555), "path": CHAT, "root_path": "", "query_string": b"",
        "headers": [(b"content-type", b"application/json")],
    }
    received_request = False
    statuses = []
    frames = []

    async def receive():
        nonlocal received_request
        if not received_request:
            received_request = True
            return {"type": "http.request", "body": json.dumps({**CALL, "stream": True}).encode()}
        await disconnect.wait()
        return {"type": "http.disconnect"}

    async def send(message):
        assert active_leases(app) == 1
        if message["type"] == "http.response.start":
            statuses.append(message["status"])
        if body := message.get("body"):
            frames.append(body)
            if where != "send-failed":
                disconnect.set()
            if where == "backpressure":
                await asyncio.Event().wait()
            if where == "send-failed":
                raise OSError("socket closed")

    async with asyncio.timeout(2):
        if where == "send-failed":
            with pytest.raises(ClientDisconnect):
                await app(scope, receive, send)
        else:
            await app(scope, receive, send)
    if where == "handshake":
        assert statuses == [] and frames == [] and handshake_closed.is_set()
    else:
        assert statuses == [200] and frames == [DELTA] and stream.closed
    assert active_leases(app) == 0
    assert await app.state.scheduler.evict_model(MODEL)


@pytest.mark.parametrize("fail", [False, True])
async def test_chat_stream_closes_on_eof_or_upstream_read_error(chat_gateway, transport, fail):
    app, client = chat_gateway
    await client.aclose()
    stream = ByteStream(DELTA, fail=fail)

    async def upstream(request):
        return httpx.Response(200, headers={"Content-Type": "text/event-stream"}, stream=stream)

    transport(upstream)
    async with app.state.scheduler.stream_invoke(InvokeRequest(model_id=MODEL, payload=CALL)) as body:
        assert active_leases(app) == 1
        assert await anext(body) == DELTA
        with pytest.raises(RuntimeError if fail else StopAsyncIteration):
            await anext(body)
    assert stream.closed and active_leases(app) == 0


@pytest.mark.parametrize("stream", [True, False])
async def test_context_overflow_reports_client_error_and_incident(chat_gateway, transport, stream):
    _app, client = chat_gateway

    async def upstream(request):
        return httpx.Response(400, json={"error": {"message":
            "Prompt too long: 37179 tokens exceeds max context window of 32768 tokens"}})

    transport(upstream)
    async with client:
        response = await client.post(CHAT, json=CALL | {"stream": stream, "max_tokens": 1})
        assert response.status_code == 400
        error = response.json()["error"]
        assert error["code"] == "context_length_exceeded"
        assert "37179" in error["message"] and "32768" in error["message"]
        incident = (await client.get("/api/incidents")).json()["recent"][0]
        assert incident["reason"] == "ContextLengthExceeded"


@pytest.mark.parametrize("pressure,expected", [("normal", 4096), ("warn", 2048), ("critical", 2048)])
async def test_chat_uses_displayed_defaults(chat_gateway, transport, memory, pressure, expected):
    app, client = chat_gateway
    scheduler = app.state.scheduler
    model = scheduler.get_model(MODEL)
    model.engine_config.update(context_size=65536, working_context=49152, request_defaults={"max_tokens": 4096})
    # Cold-load admission is tested separately. Simulate pressure changing on a warm slot.
    handle = await scheduler.acquire(MODEL)
    await scheduler.release(handle)
    memory.pressure_level = pressure

    async def upstream(request):
        payload = json.loads(request.content)
        if payload["stream"]:
            return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=DONE)
        return httpx.Response(200, json={"choices": []})
    calls = transport(upstream)
    async with client:
        # The API and scheduler share the injected snapshot from the fixture.
        rows = (await client.get("/api/model-recommendations")).json()["data"]
        profile = next(row for row in rows if row["model"] == MODEL)
        assert profile["defaults"]["max_tokens"] == expected
        for stream in (False, True):
            assert (await client.post(CHAT, json=CALL | {"stream": stream})).is_success
        assert (await client.post(CHAT, json=CALL | {"max_tokens": 1})).is_success
        assert (await client.post(CHAT, json=CALL | {"max_completion_tokens": 17})).is_success
    bodies = [json.loads(r.content) for r in calls]
    assert [p.get("max_tokens") for p in bodies] == [expected, expected, 1, None]
    assert bodies[-1]["max_completion_tokens"] == 17


async def test_stale_orca_pi_recovers_output_budget(chat_gateway, transport):
    app, client = chat_gateway
    model = app.state.scheduler.get_model(MODEL)
    model.engine_config.update(context_size=49152, legacy_pi_context=32768,
                               working_context=49152, request_defaults={"max_tokens": 4096})

    async def upstream(request):
        data = json.loads(request.content)
        if data["stream"]:
            return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=DONE)
        return httpx.Response(200, json={"choices": [{"finish_reason": "length"}], "usage": {"prompt_tokens": 37187}})

    calls = transport(upstream)
    body = CALL | {"messages": [{"role": "system", "content": "You are a bot that runs in Orca."}, *CALL["messages"]],
                   "tools": TOOLS, "max_completion_tokens": 1, "stream": True}
    async with client:
        result = await client.post(CHAT, json=body, headers={"User-Agent": "pi/1.7.0"})
        assert result.status_code == 200
        payloads = [json.loads(r.content) for r in calls]
        assert len(payloads) == 2 and not payloads[0]["stream"]
        assert payloads[1]["max_completion_tokens"] == 4096 and "max_tokens" not in payloads[1]
        assert payloads[1]["messages"] == body["messages"] and payloads[1]["tools"] == TOOLS
        # Up-to-date clients keep explicit limits.
        await client.post(CHAT, json=body, headers={"User-Agent": "pi/1.7.0", "X-Tarmac-Catalog": "2"})
        assert json.loads(calls[-1].content)["max_completion_tokens"] == 1


@pytest.mark.parametrize(("used", "probe_text", "finish", "budget"), [
    (30229, "", "length", 16384), (131060, "", "length", 12), (131072, "", "length", 0),
    (30229, "主", "length", 16384), (30229, "A", "stop", 1), (100, "", "length", 1),
])
async def test_splash_orca_recovers_only_truncated_long_turns(chat_gateway, transport, used, probe_text, finish, budget):
    from pathlib import Path

    from tarmac.config import load_model_catalog

    catalog = load_model_catalog(Path(__file__).resolve().parents[1] / "config/models.yaml")
    config = next(m.engine_config for m in catalog.models if m.id == "splash-qwen3.8-27b-q8")
    app, client = chat_gateway
    app.state.scheduler.get_model(MODEL).engine_config.update(config)

    async def upstream(request):
        if json.loads(request.content)["stream"]:
            return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=DONE)
        return httpx.Response(200, json={"choices": [{"message": {"content": probe_text}, "finish_reason": finish}],
                                         "usage": {"prompt_tokens": used}})

    calls = transport(upstream)
    body = CALL | {"messages": [{"role": "system", "content": "You are a bot that runs in Orca."}, *CALL["messages"]],
                   "tools": TOOLS, "max_completion_tokens": 1, "stream": True}
    async with client:
        response = await client.post(CHAT, json=body, headers={"User-Agent": "pi/1.7.0", "X-Tarmac-Catalog": "2"})
    if budget == 0:
        assert response.status_code == 400
        assert response.json()["error"]["code"] == "context_length_exceeded"
        assert len(calls) == 1
    else:
        assert response.status_code == 200
        assert json.loads(calls[-1].content)["max_completion_tokens"] == budget


async def test_gateway_splash_managed_alias_and_canonical_id_both_succeed(
    config, guard, memory, transport, tmp_path, monkeypatch,
):
    from unittest.mock import AsyncMock

    from tarmac.adapters.splash import SplashAdapter
    from tarmac.models import ModelCatalog, ModelSpec

    remote = "synthetic0x/Qwen4-35B-A3B-Heretic-GGUF:Q6_K"
    model = ModelSpec(
        id="splash-qwen4-35b-a3b-q6k",
        name="Qwen4 35B-A3B",
        modality="vlm",
        engine="splash",
        path=tmp_path / "splash-qwen4",
        est_ram_gb=32,
        tier="exclusive",
        engine_config={
            "managed": True,
            "remote_model": remote,
            "client_aliases": ["qwen4-35b-splash", "qwen4-35b-a3b-splash"],
        },
    )

    class ManagedSplashStub(SplashAdapter):
        async def start(self, m):
            self._servers[m.id] = ChatServer("http://127.0.0.1:19178", remote)

        def headers(self, m, server):
            return {"Authorization": "Bearer TEST_SPLASH_TOKEN"}

    registry = AdapterRegistry()
    registry.register(ManagedSplashStub(config.storage))
    app = create_app(config, ModelCatalog(models=[model]), registry, lambda: memory, guard, start_worker=False)
    monkeypatch.setattr(app.state.scheduler, "external_services", AsyncMock(return_value=[]))

    async def upstream(request):
        body = json.loads(request.content)
        if body["model"] != remote:
            return httpx.Response(404, json={"error": {"code": "model_not_found"}})
        if body.get("stream"):
            return httpx.Response(200, headers={"Content-Type": "text/event-stream"}, content=DONE)
        return httpx.Response(200, json={"choices": [{"message": {"role": "assistant", "content": "OK"}}]})

    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    calls = transport(upstream)
    async with client:
        for req_model in ("qwen4-35b-splash", "splash-qwen4-35b-a3b-q6k"):
            resp = await client.post(CHAT, json={"model": req_model, "messages": [{"role": "user", "content": "Hi"}]})
            assert resp.status_code == 200
            stream_resp = await client.post(
                CHAT, json={"model": req_model, "messages": [{"role": "user", "content": "Hi"}], "stream": True},
            )
            assert stream_resp.status_code == 200
            assert stream_resp.content == DONE
    assert [json.loads(c.content)["model"] for c in calls] == [remote, remote, remote, remote]
