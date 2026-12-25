import asyncio
import json
import logging
import socket
import threading
import time

import httpx
import pytest
import uvicorn
from fastapi import FastAPI, Request
from fastapi.responses import JSONResponse
from typer.testing import CliRunner

from tarmac.adapters._chat import ChatAdapter, ChatServer
from tarmac.adapters.registry import AdapterRegistry
from tarmac.cli import app as cli_app
from tarmac.gateway.app import create_app
from tarmac.models import InvokeResult, Modality, ModelCatalog, ModelSpec, ResidencyTier


class FakeClock:
    def __init__(self, start: float = 1000.0):
        self.now = start

    def __call__(self) -> float:
        return self.now

    def advance(self, seconds: float) -> float:
        self.now += seconds
        return self.now


class EphemeralChatAdapter(ChatAdapter):
    """Minimal ChatAdapter bound to an ephemeral loopback HTTP upstream server."""

    name = "llama_cpp"

    def __init__(self, storage_cfg, base_url: str):
        super().__init__(storage_cfg)
        self._base_url = base_url

    async def start(self, model: ModelSpec) -> None:
        self._servers[model.id] = ChatServer(self._base_url, model.id)

    async def stop(self, model: ModelSpec) -> None:
        self._servers.pop(model.id, None)


def _start_uvicorn_in_thread(app: FastAPI) -> tuple[str, uvicorn.Server, threading.Thread]:
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
    sock.listen(32)
    server = uvicorn.Server(uvicorn.Config(app, host="127.0.0.1", port=port, log_level="error"))
    thread = threading.Thread(target=server.run, kwargs={"sockets": [sock]}, daemon=True)
    thread.start()
    deadline = time.monotonic() + 5.0
    while not server.started and time.monotonic() < deadline:
        time.sleep(0.01)
    assert server.started, "Ephemeral uvicorn server failed to start"
    return f"http://127.0.0.1:{port}", server, thread


def _stop_uvicorn(server: uvicorn.Server, thread: threading.Thread) -> None:
    server.should_exit = True
    thread.join(timeout=5.0)


async def test_guard1_loaded_only_and_validation(config, catalog, registry, memory, guard, mock):
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    transport = httpx.ASGITransport(app=app)
    async with app.router.lifespan_context(app), httpx.AsyncClient(transport=transport, base_url="http://localhost") as api:
        # Unloaded model -> 202 skipped/model_not_loaded; never cold-loads.
        res = await api.post("/api/prefill", json={
            "model": "warm-a",
            "messages": [{"role": "user", "content": "Hello"}],
        })
        assert res.status_code == 202
        assert res.json() == {"status": "skipped", "reason": "model_not_loaded", "model": "warm-a"}
        assert mock.loaded == set()
        assert mock.lifecycle_log == []
        assert mock.invocation_log == []

        # Load another model (warm-b); prefilling unloaded warm-a must NOT evict warm-b.
        assert (await api.post("/api/models/warm-b/load")).status_code == 200
        assert mock.loaded == {"warm-b"}
        res2 = await api.post("/api/prefill", json={
            "model": "warm-a",
            "messages": [{"role": "user", "content": "Hello"}],
        })
        assert res2.status_code == 202
        assert res2.json()["reason"] == "model_not_loaded"
        assert mock.loaded == {"warm-b"}

        # Unknown model -> 404; non-chat modality -> 400.
        assert (await api.post("/api/prefill", json={"model": "missing", "messages": [{"role": "user", "content": "x"}]})).status_code == 404
        assert (await api.post("/api/prefill", json={"model": "micro", "messages": [{"role": "user", "content": "x"}]})).status_code == 400


async def test_guard2_slot_busy_active_request_concurrent_prefill_and_queued_job(
    config, catalog, registry, memory, guard, mock, monkeypatch,
):
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    chat_entered = asyncio.Event()
    chat_release = asyncio.Event()
    prefill_entered = asyncio.Event()
    prefill_release = asyncio.Event()
    original_invoke = mock.invoke

    async def controlled_invoke(model, request, **kwargs):
        if request.payload.get("messages", [{}])[-1].get("content") == "hold-chat":
            chat_entered.set()
            await chat_release.wait()
        elif request.payload.get("messages", [{}])[-1].get("content") == "hold-prefill":
            prefill_entered.set()
            await prefill_release.wait()
        return await original_invoke(model, request, **kwargs)

    monkeypatch.setattr(mock, "invoke", controlled_invoke)
    transport = httpx.ASGITransport(app=app)
    async with app.router.lifespan_context(app), httpx.AsyncClient(transport=transport, base_url="http://localhost") as api:
        assert (await api.post("/api/models/warm-a/load")).status_code == 200

        # 1. Busy due to an active real chat request.
        chat_task = asyncio.create_task(api.post("/v1/chat/completions", json={
            "model": "warm-a",
            "messages": [{"role": "user", "content": "hold-chat"}],
        }))
        await asyncio.wait_for(chat_entered.wait(), 2)
        busy_res = await api.post("/api/prefill", json={
            "model": "warm-a",
            "messages": [{"role": "user", "content": "prefix"}],
        })
        assert busy_res.status_code == 202
        assert busy_res.json() == {"status": "skipped", "reason": "slot_busy", "model": "warm-a"}
        chat_release.set()
        assert (await chat_task).status_code == 200

        # 2. Busy due to an already in-flight speculative prefill on the same slot.
        pf_task = asyncio.create_task(api.post("/api/prefill", json={
            "model": "warm-a",
            "messages": [{"role": "user", "content": "hold-prefill"}],
        }))
        await asyncio.wait_for(prefill_entered.wait(), 2)
        second_pf = await api.post("/api/prefill", json={
            "model": "warm-a",
            "messages": [{"role": "user", "content": "another-prefix"}],
        })
        assert second_pf.status_code == 202
        assert second_pf.json() == {"status": "skipped", "reason": "slot_busy", "model": "warm-a"}
        prefill_release.set()
        assert (await pf_task).status_code == 200

        # 3. Busy due to a queued job for that model.
        job_res = await api.post("/api/jobs", json={
            "model_id": "warm-a",
            "payload": {"messages": [{"role": "user", "content": "queued"}]},
        })
        assert job_res.status_code == 201
        queued_pf = await api.post("/api/prefill", json={
            "model": "warm-a",
            "messages": [{"role": "user", "content": "fresh-prefix"}],
        })
        assert queued_pf.status_code == 202
        assert queued_pf.json() == {"status": "skipped", "reason": "slot_busy", "model": "warm-a"}


async def test_guard3_prefix_dedup_ttl_alias_and_unload_invalidation(
    config, registry, memory, guard, mock, tmp_path,
):
    clock = FakeClock(500.0)
    catalog = ModelCatalog(models=[
        ModelSpec(
            id="warm-a",
            name="Warm A",
            modality=Modality.LLM,
            engine="mock",
            path=tmp_path / "warm-a",
            est_ram_gb=10.0,
            tier=ResidencyTier.WARM,
            idle_ttl_sec=60,
            engine_config={"client_aliases": ["warm-alias"]},
        ),
    ])
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    app.state.scheduler.clock = clock
    transport = httpx.ASGITransport(app=app)
    async with app.router.lifespan_context(app), httpx.AsyncClient(transport=transport, base_url="http://localhost") as api:
        assert (await api.post("/api/models/warm-a/load")).status_code == 200
        loaded_last_used = app.state.scheduler._slots["warm-a"].last_used_at

        # First prefill succeeds (HTTP 200).
        clock.advance(5.0)
        res1 = await api.post("/api/prefill", json={
            "model": "warm-a",
            "messages": [{"role": "system", "content": "sys"}, {"role": "user", "content": "hello"}],
            "ttl_sec": 60,
        })
        assert res1.status_code == 200
        body1 = res1.json()
        assert body1["status"] == "warmed"
        assert body1["model"] == "warm-a"
        assert len(body1["prefix_hash"]) == 64
        assert len(mock.invocation_log) == 1
        # Speculative prefill must not extend slot idle last_used_at.
        assert app.state.scheduler._slots["warm-a"].last_used_at == loaded_last_used

        # Same prefix via reordered JSON keys + alias within TTL -> already_warm.
        clock.advance(20.0)
        res2 = await api.post("/api/prefill", json={
            "model": "warm-alias",
            "messages": [{"content": "sys", "role": "system"}, {"content": "hello", "role": "user"}],
            "ttl_sec": 60,
        })
        assert res2.status_code == 202
        assert res2.json()["status"] == "skipped"
        assert res2.json()["reason"] == "already_warm"
        assert res2.json()["prefix_hash"] == body1["prefix_hash"]
        assert len(mock.invocation_log) == 1

        # TTL expired -> re-warms cleanly.
        clock.advance(45.0)
        res3 = await api.post("/api/prefill", json={
            "model": "warm-a",
            "messages": [{"role": "system", "content": "sys"}, {"role": "user", "content": "hello"}],
            "ttl_sec": 60,
        })
        assert res3.status_code == 200
        assert res3.json()["status"] == "warmed"
        assert len(mock.invocation_log) == 2

        # Unload clears dedup cache; reloading immediately warms fresh even within TTL.
        assert (await api.post("/api/models/warm-a/unload")).json()["unloaded"] is True
        assert (await api.post("/api/models/warm-a/load")).status_code == 200
        clock.advance(1.0)
        res4 = await api.post("/api/prefill", json={
            "model": "warm-a",
            "messages": [{"role": "system", "content": "sys"}, {"role": "user", "content": "hello"}],
            "ttl_sec": 60,
        })
        assert res4.status_code == 200
        assert res4.json()["status"] == "warmed"
        assert len(mock.invocation_log) == 3


async def test_guard4_forces_max_tokens_1_non_stream_and_preserves_last_generation(
    config, catalog, registry, memory, guard, mock, monkeypatch,
):
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)

    async def timed_invoke(model, request, **kwargs):
        mock.invocation_log.append(request)
        if request.payload.get("max_tokens") == 1:
            return InvokeResult(data={
                "choices": [{"index": 0, "message": {"role": "assistant", "content": "."}, "finish_reason": "length"}],
                "usage": {"prompt_tokens": 2048, "completion_tokens": 1, "generation_tokens_per_second": 999.0},
                "timings": {"prompt_n": 2048, "predicted_n": 1, "predicted_per_second": 3.5},
            })
        return InvokeResult(data={
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "Real answer"}, "finish_reason": "stop"}],
            "usage": {"prompt_tokens": 120, "completion_tokens": 64, "generation_tokens_per_second": 48.6},
            "timings": {"prompt_n": 120, "predicted_n": 64, "predicted_per_second": 48.6},
        })

    monkeypatch.setattr(mock, "invoke", timed_invoke)
    transport = httpx.ASGITransport(app=app)
    async with app.router.lifespan_context(app), httpx.AsyncClient(transport=transport, base_url="http://localhost") as api:
        assert (await api.post("/api/models/warm-a/load")).status_code == 200

        # Prefill with attempts to override max_tokens/stream -> forced to max_tokens=1, stream=False.
        pf = await api.post("/api/prefill", json={
            "model": "warm-a",
            "messages": [{"role": "user", "content": "warm me"}],
            "max_tokens": 512,
            "max_completion_tokens": 1024,
            "stream": True,
            "stream_options": {"include_usage": True},
        })
        assert pf.status_code == 200
        assert pf.json()["prompt_tokens"] == 2048
        sent = mock.invocation_log[-1].payload
        assert sent["max_tokens"] == 1
        assert sent["stream"] is False
        assert "max_completion_tokens" not in sent
        assert "stream_options" not in sent
        # ActivityBoard.last_generation must remain None after prefill.
        assert app.state.scheduler.activity.last_generation is None
        assert (await api.get("/api/activity")).json()["last_generation"] is None

        # Run a real chat completion -> populates last_generation.
        real = await api.post("/v1/chat/completions", json={
            "model": "warm-a",
            "messages": [{"role": "user", "content": "real question"}],
            "max_tokens": 128,
        })
        assert real.status_code == 200
        real_gen = app.state.scheduler.activity.last_generation
        assert real_gen is not None
        assert real_gen["tok_per_sec"] == pytest.approx(48.6)
        assert real_gen["output_tokens"] == 64

        # Another prefill with a new prefix must NOT overwrite last_generation!
        pf2 = await api.post("/api/prefill", json={
            "model": "warm-a",
            "messages": [{"role": "user", "content": "warm me second time"}],
        })
        assert pf2.status_code == 200
        assert app.state.scheduler.activity.last_generation == real_gen


@pytest.mark.parametrize("trigger", ["chat", "chat_stream", "invoke", "unload"])
async def test_guard5_preemptive_cancellation_via_asgi(
    config, catalog, registry, memory, guard, mock, monkeypatch, caplog, trigger,
):
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    events: list[str] = []
    prefill_started = asyncio.Event()
    original_invoke = mock.invoke

    async def tracked_invoke(model, request, **kwargs):
        if request.payload.get("max_tokens") == 1:
            events.append("prefill_start")
            prefill_started.set()
            try:
                await asyncio.Future()
            except asyncio.CancelledError:
                events.append("prefill_cancelled")
                raise
        events.append("real_start")
        return await original_invoke(model, request, **kwargs)

    monkeypatch.setattr(mock, "invoke", tracked_invoke)
    transport = httpx.ASGITransport(app=app)
    with caplog.at_level(logging.ERROR):
        async with app.router.lifespan_context(app), httpx.AsyncClient(transport=transport, base_url="http://localhost") as api:
            assert (await api.post("/api/models/warm-a/load")).status_code == 200

            pf_task = asyncio.create_task(api.post("/api/prefill", json={
                "model": "warm-a",
                "messages": [{"role": "user", "content": "long context"}],
            }))
            await asyncio.wait_for(prefill_started.wait(), 2)

            if trigger == "chat":
                res = await api.post("/v1/chat/completions", json={
                    "model": "warm-a",
                    "messages": [{"role": "user", "content": "urgent"}],
                    "max_tokens": 16,
                })
                assert res.status_code == 200
                expected_reason = "interactive_request"
            elif trigger == "chat_stream":
                res = await api.post("/v1/chat/completions", json={
                    "model": "warm-a",
                    "messages": [{"role": "user", "content": "urgent"}],
                    "max_tokens": 16,
                    "stream": True,
                })
                assert res.status_code == 200
                assert "[DONE]" in res.text
                expected_reason = "interactive_request"
            elif trigger == "invoke":
                res = await api.post("/api/invoke", json={
                    "model_id": "warm-a",
                    "payload": {"messages": [{"role": "user", "content": "urgent"}], "max_tokens": 16},
                })
                assert res.status_code == 200
                expected_reason = "interactive_request"
            else:
                res = await api.post("/api/models/warm-a/unload")
                assert res.status_code == 200
                assert res.json()["unloaded"] is True
                expected_reason = "slot_unloading"

            pf_res = await asyncio.wait_for(pf_task, 2)
            assert pf_res.status_code == 202
            assert pf_res.json()["status"] == "preempted"
            assert pf_res.json()["reason"] == expected_reason

            if trigger != "unload":
                assert events == ["prefill_start", "prefill_cancelled", "real_start"]
                assert app.state.scheduler._slots["warm-a"].active_requests == 0
                # Preempted prefix was NOT cached as warm.
                assert not app.state.scheduler._prefill_warm.get("warm-a")
            else:
                assert events == ["prefill_start", "prefill_cancelled"]
                assert "warm-a" not in app.state.scheduler._slots

            # No error-level log noise and no incident recorded.
            assert not [rec for rec in caplog.records if rec.levelno >= logging.ERROR]
            incidents = (await api.get("/api/incidents")).json()
            assert incidents["recent"] == []


async def test_guard5_exclusive_eviction_and_idle_reaper_preempt_prefill(
    config, catalog, registry, memory, guard, mock, monkeypatch,
):
    clock = FakeClock(100.0)
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    app.state.scheduler.clock = clock
    prefill_started = asyncio.Event()
    original_invoke = mock.invoke

    async def slow_prefill(model, request, **kwargs):
        if request.payload.get("max_tokens") == 1:
            prefill_started.set()
            await asyncio.Future()
        return await original_invoke(model, request, **kwargs)

    monkeypatch.setattr(mock, "invoke", slow_prefill)
    transport = httpx.ASGITransport(app=app)
    async with app.router.lifespan_context(app), httpx.AsyncClient(transport=transport, base_url="http://localhost") as api:
        # 1. Loading an exclusive model evicts warm-a and preempts warm-a's in-flight prefill.
        assert (await api.post("/api/models/warm-a/load")).status_code == 200
        pf_task = asyncio.create_task(api.post("/api/prefill", json={
            "model": "warm-a",
            "messages": [{"role": "user", "content": "evict-me"}],
        }))
        await asyncio.wait_for(prefill_started.wait(), 2)
        assert (await api.post("/api/models/exclusive/load")).status_code == 200
        pf_res = await asyncio.wait_for(pf_task, 2)
        assert pf_res.status_code == 202
        assert pf_res.json()["status"] == "preempted"
        assert pf_res.json()["reason"] == "interactive_request"
        assert "warm-a" not in app.state.scheduler._slots
        assert "exclusive" in app.state.scheduler._slots

        # 2. Idle reaper reaps an expired slot even if a speculative prefill is in-flight.
        assert (await api.post("/api/models/warm-a/load")).status_code == 200
        prefill_started.clear()
        pf_task2 = asyncio.create_task(api.post("/api/prefill", json={
            "model": "warm-a",
            "messages": [{"role": "user", "content": "reap-me"}],
        }))
        await asyncio.wait_for(prefill_started.wait(), 2)
        clock.advance(15.0)  # warm-a idle_ttl_sec is 10
        evicted = await app.state.scheduler.reap_idle_once()
        assert evicted == ["warm-a"]
        pf_res2 = await asyncio.wait_for(pf_task2, 2)
        assert pf_res2.status_code == 202
        assert pf_res2.json()["status"] == "preempted"
        assert pf_res2.json()["reason"] == "slot_unloading"


async def test_prefill_caller_disconnect_cancels_upstream_and_releases_slot(
    config, catalog, registry, memory, guard, mock, monkeypatch,
):
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    entered = asyncio.Event()
    cleaned = asyncio.Event()

    async def hanging(model, request, **kwargs):
        entered.set()
        try:
            await asyncio.Future()
        finally:
            cleaned.set()

    monkeypatch.setattr(mock, "invoke", hanging)
    async with app.router.lifespan_context(app):
        scheduler = app.state.scheduler
        async with scheduler.lease("warm-a"):
            pass
        from tarmac.models import InvokeRequest

        caller = asyncio.create_task(scheduler.speculative_prefill(
            InvokeRequest(model_id="warm-a", payload={"messages": [{"role": "user", "content": "drop"}]}),
            prefix_digest="abc",
        ))
        await asyncio.wait_for(entered.wait(), 2)
        caller.cancel()
        with pytest.raises(asyncio.CancelledError):
            await caller
        assert cleaned.is_set()
        assert scheduler._slots["warm-a"].active_requests == 0
        assert not scheduler._prefill_tasks


def test_guard5_ephemeral_http_single_slot_upstream_abort_and_cli(config, memory, guard, tmp_path):
    """End-to-end ephemeral-port HTTP test verifying real httpx TCP abort on a single-slot upstream and CLI."""
    upstream_state = {
        "in_flight": 0,
        "prefill_started": threading.Event(),
        "prefill_disconnected": threading.Event(),
        "real_saw_clean_slot": False,
        "requests": [],
    }

    upstream_app = FastAPI()

    @upstream_app.get("/health")
    async def upstream_health():
        return {"status": "ok"}

    @upstream_app.post("/v1/chat/completions")
    async def upstream_chat(request: Request):
        body = await request.json()
        upstream_state["requests"].append(body)
        if body.get("max_tokens") == 1 and body.get("messages", [{}])[-1].get("content") == "slow-prefill":
            upstream_state["in_flight"] += 1
            upstream_state["prefill_started"].set()
            try:
                # Simulate a long prompt prefill; detect client TCP disconnect promptly.
                for _ in range(200):
                    if await request.is_disconnected():
                        upstream_state["prefill_disconnected"].set()
                        return JSONResponse({"cancelled": True}, status_code=499)
                    await asyncio.sleep(0.01)
                return JSONResponse({"choices": [{"message": {"role": "assistant", "content": "."}}]})
            finally:
                upstream_state["in_flight"] -= 1

        # Wait briefly if TCP FIN is still propagating on localhost, then verify slot is free.
        deadline = time.monotonic() + 1.0
        while upstream_state["in_flight"] > 0 and time.monotonic() < deadline:
            await asyncio.sleep(0.01)
        upstream_state["real_saw_clean_slot"] = upstream_state["in_flight"] == 0
        return JSONResponse({
            "id": "chatcmpl-upstream",
            "object": "chat.completion",
            "created": int(time.time()),
            "model": body["model"],
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "ok"}, "finish_reason": "stop"}],
            "usage": {"prompt_tokens": 512, "completion_tokens": 12, "generation_tokens_per_second": 42.0},
        })

    upstream_url, upstream_server, upstream_thread = _start_uvicorn_in_thread(upstream_app)
    try:
        catalog = ModelCatalog(models=[
            ModelSpec(
                id="llama-single",
                name="Llama Single Slot",
                modality=Modality.LLM,
                engine="llama_cpp",
                path=tmp_path / "llama.gguf",
                est_ram_gb=12.0,
                tier=ResidencyTier.WARM,
                idle_ttl_sec=60,
                requires_external_ssd=False,
            ),
        ])
        reg = AdapterRegistry()
        reg.register(EphemeralChatAdapter(config.storage, upstream_url))
        gw_app = create_app(config, catalog, reg, lambda: memory, guard, start_worker=False)
        gw_url, gw_server, gw_thread = _start_uvicorn_in_thread(gw_app)
        try:
            with httpx.Client(trust_env=False, timeout=10.0) as client:
                assert client.post(f"{gw_url}/api/models/llama-single/load").status_code == 200

                # Launch slow prefill over real TCP in background thread.
                pf_box: dict[str, httpx.Response] = {}

                def run_pf():
                    with httpx.Client(trust_env=False, timeout=10.0) as pf_client:
                        pf_box["resp"] = pf_client.post(f"{gw_url}/api/prefill", json={
                            "model": "llama-single",
                            "messages": [{"role": "user", "content": "slow-prefill"}],
                        })

                pf_thread = threading.Thread(target=run_pf)
                pf_thread.start()
                assert upstream_state["prefill_started"].wait(timeout=3.0)

                # Send real interactive chat request -> must preempt prefill & abort upstream TCP.
                real_resp = client.post(f"{gw_url}/v1/chat/completions", json={
                    "model": "llama-single",
                    "messages": [{"role": "user", "content": "real user prompt"}],
                    "max_tokens": 32,
                })
                assert real_resp.status_code == 200
                assert real_resp.json()["choices"][0]["message"]["content"] == "ok"

                pf_thread.join(timeout=3.0)
                assert not pf_thread.is_alive()
                assert pf_box["resp"].status_code == 202
                assert pf_box["resp"].json()["status"] == "preempted"
                assert pf_box["resp"].json()["reason"] == "interactive_request"
                assert upstream_state["prefill_disconnected"].wait(timeout=2.0)
                assert upstream_state["real_saw_clean_slot"] is True

            # Verify CLI `tarmac prefill` against the live ephemeral gateway.
            runner = CliRunner()
            r1 = runner.invoke(cli_app, [
                "prefill", "--model", "llama-single", "--text", "CLI warm text",
                "--url", gw_url, "--ttl", "60", "--json",
            ])
            assert r1.exit_code == 0, r1.output
            d1 = json.loads(r1.output)
            assert d1["status"] == "warmed"
            assert d1["prompt_tokens"] == 512

            # Dedup via CLI second call.
            r2 = runner.invoke(cli_app, [
                "prefill", "--model", "llama-single", "--text", "CLI warm text",
                "--url", gw_url, "--ttl", "60", "--json",
            ])
            assert r2.exit_code == 0, r2.output
            d2 = json.loads(r2.output)
            assert d2["status"] == "skipped"
            assert d2["reason"] == "already_warm"

            # File input: plain text file & JSON messages file.
            txt_file = tmp_path / "prefix.txt"
            txt_file.write_text("Plain text prefix from file", encoding="utf-8")
            r3 = runner.invoke(cli_app, [
                "prefill", "--model", "llama-single", "--file", str(txt_file),
                "--url", gw_url, "--json",
            ])
            assert r3.exit_code == 0, r3.output
            assert json.loads(r3.output)["status"] == "warmed"

            msg_file = tmp_path / "messages.json"
            msg_file.write_text(json.dumps({
                "messages": [{"role": "system", "content": "sys"}, {"role": "user", "content": "hi"}],
                "tools": [{"type": "function", "function": {"name": "ping"}}],
            }), encoding="utf-8")
            r4 = runner.invoke(cli_app, [
                "prefill", "--model", "llama-single", "--file", str(msg_file),
                "--url", gw_url, "--json",
            ])
            assert r4.exit_code == 0, r4.output
            assert json.loads(r4.output)["status"] == "warmed"
            last_upstream = upstream_state["requests"][-1]
            assert last_upstream["max_tokens"] == 1
            assert last_upstream["stream"] is False
            assert last_upstream["tools"] == [{"type": "function", "function": {"name": "ping"}}]

            # CLI rejects missing or conflicting --file / --text.
            assert runner.invoke(cli_app, ["prefill", "--model", "llama-single", "--url", gw_url]).exit_code != 0
            assert runner.invoke(cli_app, [
                "prefill", "--model", "llama-single", "--text", "a", "--file", str(txt_file), "--url", gw_url,
            ]).exit_code != 0
        finally:
            _stop_uvicorn(gw_server, gw_thread)
    finally:
        _stop_uvicorn(upstream_server, upstream_thread)


@pytest.mark.parametrize("mode", ["cancel_prefill", "caller_cancel"])
async def test_p0_same_tick_cancellation_does_not_leak_active_requests(
    config, catalog, registry, memory, guard, mock, mode,
):
    from tarmac.models import InvokeRequest

    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    async with app.router.lifespan_context(app):
        scheduler = app.state.scheduler
        async with scheduler.lease("warm-a"):
            pass
        slot = scheduler._slots["warm-a"]

        # Schedule pf_caller first, then trigger_cancel in the SAME event-loop tick.
        # pf_caller synchronously increments active_requests and creates `_run` (queued AFTER trigger_cancel),
        # so trigger_cancel fires BEFORE `_run()` executes its first line.
        pf_caller = asyncio.create_task(scheduler.speculative_prefill(
            InvokeRequest(model_id="warm-a", payload={"messages": [{"role": "user", "content": "same-tick"}]}),
            prefix_digest="same-tick-digest",
        ))

        async def trigger_cancel():
            if mode == "cancel_prefill":
                cancelled = await scheduler.cancel_prefill("warm-a", reason="interactive_request")
                assert cancelled is True
                # Immediately after cancel_prefill returns, slot must already be clean.
                assert slot.active_requests == 0
                assert slot.drain_event.is_set()
                assert not scheduler._prefill_tasks
            else:
                pf_caller.cancel()

        cancel_task = asyncio.create_task(trigger_cancel())
        await cancel_task

        if mode == "cancel_prefill":
            outcome = await pf_caller
            assert outcome.status == "preempted"
            assert outcome.reason == "interactive_request"
        else:
            with pytest.raises(asyncio.CancelledError):
                await pf_caller

        assert slot.active_requests == 0
        assert slot.drain_event.is_set()
        assert not scheduler._prefill_tasks
        # Eviction must succeed immediately without DrainTimeoutError.
        assert await scheduler.evict_model("warm-a") is True


async def test_p1_background_inference_vs_prefill_single_slot_race(
    config, catalog, registry, memory, guard, mock, monkeypatch,
):
    from tarmac.models import InvokeRequest

    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    in_flight = 0
    max_concurrent = 0
    bg_in_volume = threading.Event()
    release_volume = threading.Event()
    prefill_entered = asyncio.Event()
    bg_checking = False

    original_status = guard.status

    def gated_status():
        if bg_checking:
            bg_in_volume.set()
            release_volume.wait(timeout=3.0)
        return original_status()

    monkeypatch.setattr(guard, "status", gated_status)

    async def counting_invoke(model, request, **kwargs):
        nonlocal in_flight, max_concurrent
        in_flight += 1
        max_concurrent = max(max_concurrent, in_flight)
        try:
            if request.payload.get("max_tokens") == 1:
                prefill_entered.set()
                await asyncio.sleep(0.15)
            else:
                await asyncio.sleep(0.05)
            return InvokeResult(data={"text": "ok"})
        finally:
            in_flight -= 1

    monkeypatch.setattr(mock, "invoke", counting_invoke)

    async with app.router.lifespan_context(app):
        scheduler = app.state.scheduler
        async with scheduler.lease("warm-a"):
            pass
        scheduler._quiet_until = -1.0

        # Start background inference; it yields inside `_require_volume`.
        bg_checking = True
        bg_task = asyncio.create_task(scheduler.run_background(
            "text",
            InvokeRequest(model_id="warm-a", payload={"messages": [{"role": "user", "content": "bg"}]}),
            memory,
            0,
            False,
        ))
        # Wait until background task is blocked in `_require_volume` thread.
        await asyncio.to_thread(bg_in_volume.wait, 2.0)
        assert bg_in_volume.is_set()

        # Attempt speculative prefill while background inference is already active.
        pf_task = asyncio.create_task(scheduler.speculative_prefill(
            InvokeRequest(model_id="warm-a", payload={"messages": [{"role": "user", "content": "pf"}]}),
            prefix_digest="race-digest",
        ))
        await asyncio.sleep(0.02)
        bg_checking = False
        release_volume.set()

        pf_outcome = await asyncio.wait_for(pf_task, 3.0)
        bg_result = await asyncio.wait_for(bg_task, 3.0)
        assert bg_result.data == {"text": "ok"}
        assert pf_outcome.status in {"skipped", "preempted"}
        assert max_concurrent <= 1

        # Also verify `_acquire()` itself preempts an already-in-flight prefill even if `foreground()` is bypassed.
        prefill_entered.clear()
        pf_task2 = asyncio.create_task(scheduler.speculative_prefill(
            InvokeRequest(model_id="warm-a", payload={"messages": [{"role": "user", "content": "pf2"}]}),
            prefix_digest="race-digest-2",
        ))
        await asyncio.wait_for(prefill_entered.wait(), 2.0)
        lease = await scheduler._acquire(scheduler.get_model("warm-a"))
        try:
            pf_outcome2 = await asyncio.wait_for(pf_task2, 2.0)
            assert pf_outcome2.status == "preempted"
            # While any lease is held, prefill_skip_reason reports slot_busy even for another co-resident model.
            assert scheduler.prefill_skip_reason("warm-a") == "slot_busy"
        finally:
            await scheduler.release(lease)


async def test_p1_cross_model_foreground_preempts_prefill_and_memory_history_evicts_prefill_only(
    config, catalog, registry, memory, guard, mock, monkeypatch,
):
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    prefill_started = asyncio.Event()
    original_invoke = mock.invoke

    async def slow_prefill(model, request, **kwargs):
        if request.payload.get("max_tokens") == 1:
            prefill_started.set()
            await asyncio.Future()
        return await original_invoke(model, request, **kwargs)

    monkeypatch.setattr(mock, "invoke", slow_prefill)
    transport = httpx.ASGITransport(app=app)
    async with app.router.lifespan_context(app), httpx.AsyncClient(transport=transport, base_url="http://localhost") as api:
        # 1. Cross-model foreground preemption: warm-a and warm-b are co-resident (20 + 14 <= 38 soft budget).
        assert (await api.post("/api/models/warm-a/load")).status_code == 200
        assert (await api.post("/api/models/warm-b/load")).status_code == 200
        pf_task = asyncio.create_task(api.post("/api/prefill", json={
            "model": "warm-a",
            "messages": [{"role": "user", "content": "cross-model"}],
        }))
        await asyncio.wait_for(prefill_started.wait(), 2)

        # Foreground request arrives for warm-b -> must preempt warm-a's prefill to avoid GPU contention.
        res_b = await api.post("/v1/chat/completions", json={
            "model": "warm-b",
            "messages": [{"role": "user", "content": "hello b"}],
            "max_tokens": 16,
        })
        assert res_b.status_code == 200
        pf_res = await asyncio.wait_for(pf_task, 2)
        assert pf_res.status_code == 202
        assert pf_res.json()["status"] == "preempted"
        assert pf_res.json()["reason"] == "interactive_request"

        # 2. _apply_memory_history treats prefill-only slot as evictable.
        scheduler = app.state.scheduler
        assert await scheduler.evict_model("warm-b") is True
        # Record a recent 507 incident for warm-c (12 GiB) so _apply_memory_history checks available_gb.
        from tarmac.core.scheduler import AdapterOperationError

        warm_c = scheduler.get_model("warm-c")
        await scheduler.incidents.record(warm_c, "inference", AdapterOperationError("oom", upstream_status=507))
        memory.available_gb = 4.0  # < 12.0 GiB incremental for warm-c

        prefill_started.clear()
        pf_task2 = asyncio.create_task(api.post("/api/prefill", json={
            "model": "warm-a",
            "messages": [{"role": "user", "content": "mem-history"}],
        }))
        await asyncio.wait_for(prefill_started.wait(), 2)

        # Direct _apply_memory_history call while warm-a only has speculative prefill active must evict warm-a.
        await scheduler._apply_memory_history(warm_c, 12.0)
        pf_res2 = await asyncio.wait_for(pf_task2, 2)
        assert pf_res2.status_code == 202
        assert pf_res2.json()["status"] == "preempted"
        assert pf_res2.json()["reason"] == "slot_unloading"
        assert "warm-a" not in scheduler._slots


async def test_p1_request_defaults_and_prefix_hash_template_kwargs(
    config, registry, memory, guard, mock, tmp_path,
):
    catalog = ModelCatalog(models=[
        ModelSpec(
            id="warm-tpl",
            name="Warm Template",
            modality=Modality.LLM,
            engine="mock",
            path=tmp_path / "warm-tpl",
            est_ram_gb=10.0,
            tier=ResidencyTier.WARM,
            idle_ttl_sec=60,
            engine_config={
                "request_defaults": {
                    "max_tokens": 16384,
                    "chat_template_kwargs": {"enable_thinking": False},
                    "reasoning_effort": "low",
                },
            },
        ),
    ])
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    transport = httpx.ASGITransport(app=app)
    async with app.router.lifespan_context(app), httpx.AsyncClient(transport=transport, base_url="http://localhost") as api:
        assert (await api.post("/api/models/warm-tpl/load")).status_code == 200
        msgs = [{"role": "user", "content": "same prompt"}]

        # 1. Non-budget request_defaults are applied while max_tokens stays forced to 1.
        r1 = await api.post("/api/prefill", json={"model": "warm-tpl", "messages": msgs})
        assert r1.status_code == 200
        sent1 = mock.invocation_log[-1].payload
        assert sent1["max_tokens"] == 1
        assert sent1["stream"] is False
        assert sent1["chat_template_kwargs"] == {"enable_thinking": False}
        assert sent1["reasoning_effort"] == "low"

        # 2. Equivalent explicit defaults + different sampling param -> already_warm.
        r2 = await api.post("/api/prefill", json={
            "model": "warm-tpl",
            "messages": msgs,
            "chat_template_kwargs": {"enable_thinking": False},
            "reasoning_effort": "low",
            "temperature": 0.7,
        })
        assert r2.status_code == 202
        assert r2.json()["reason"] == "already_warm"
        assert len(mock.invocation_log) == 1

        # 3. Different chat_template_kwargs must NOT collide as already_warm.
        r3 = await api.post("/api/prefill", json={
            "model": "warm-tpl",
            "messages": msgs,
            "chat_template_kwargs": {"enable_thinking": True},
        })
        assert r3.status_code == 200
        assert r3.json()["prefix_hash"] != r1.json()["prefix_hash"]
        assert mock.invocation_log[-1].payload["chat_template_kwargs"] == {"enable_thinking": True}

        # 4. Different reasoning_effort must NOT collide as already_warm.
        r4 = await api.post("/api/prefill", json={
            "model": "warm-tpl",
            "messages": msgs,
            "reasoning_effort": "high",
        })
        assert r4.status_code == 200
        assert r4.json()["prefix_hash"] not in {r1.json()["prefix_hash"], r3.json()["prefix_hash"]}
        assert mock.invocation_log[-1].payload["reasoning_effort"] == "high"


def test_p2_cli_prefill_dirty_input_validation(tmp_path):
    runner = CliRunner()
    url = "http://127.0.0.1:1"  # Validation must fail before any HTTP call.

    # 1. Non-UTF-8 binary file exits cleanly with diagnostic message (no unhandled UnicodeDecodeError).
    bin_file = tmp_path / "binary.bin"
    bin_file.write_bytes(b"\xff\xfe\x00\x80")
    r_bin = runner.invoke(cli_app, ["prefill", "--model", "warm-a", "--file", str(bin_file), "--url", url])
    assert r_bin.exit_code != 0
    assert r_bin.exception is None or isinstance(r_bin.exception, SystemExit)
    assert "UTF-8" in r_bin.output or "utf-8" in r_bin.output.lower()

    # 2. Whitespace-only --text rejected consistently with --file.
    r_ws = runner.invoke(cli_app, ["prefill", "--model", "warm-a", "--text", "   \n\t ", "--url", url])
    assert r_ws.exit_code != 0

    # 3. Malformed {"messages": [...]} payloads rejected cleanly.
    for idx, bad in enumerate((
        {"messages": [{"content": "missing role"}]},
        {"messages": [{"role": "   ", "content": "blank role"}]},
        {"messages": ["not-a-dict"]},
        {"messages": []},
    )):
        bad_file = tmp_path / f"bad-{idx}.json"
        bad_file.write_text(json.dumps(bad), encoding="utf-8")
        r_bad = runner.invoke(cli_app, ["prefill", "--model", "warm-a", "--file", str(bad_file), "--url", url])
        assert r_bad.exit_code != 0, f"Expected failure for {bad}: {r_bad.output}"

    # 4. --ttl above server schema max (86400) rejected cleanly.
    r_ttl = runner.invoke(cli_app, ["prefill", "--model", "warm-a", "--text", "hello", "--ttl", "86401", "--url", url])
    assert r_ttl.exit_code != 0
