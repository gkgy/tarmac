import asyncio
import json
from pathlib import Path

import httpx
import pytest

from tarmac.adapters._chat import ChatAdapter, ChatServer
from tarmac.adapters.registry import AdapterRegistry
from tarmac.core.activity import _MAX_SSE_LINE_BYTES, ActivityBoard, StreamMeter
from tarmac.gateway.app import create_app
from tarmac.models import InvokeRequest, Modality, ModelSpec, ResidencyTier


class FakeClock:
    def __init__(self, start: float = 100.0):
        self.now = start

    def __call__(self) -> float:
        return self.now

    def advance(self, seconds: float) -> float:
        self.now += seconds
        return self.now


class StreamingStub(ChatAdapter):
    name = "mock"

    async def start(self, model):
        self._servers[model.id] = ChatServer("http://127.0.0.1:19188", "engine-alias")


class ControlledByteStream(httpx.AsyncByteStream):
    def __init__(self, steps, *, fail=False):
        self.steps = steps
        self.fail = fail
        self.closed = False

    async def __aiter__(self):
        for item in self.steps:
            if isinstance(item, asyncio.Event):
                await item.wait()
            elif callable(item):
                item()
            else:
                yield item
        if self.fail:
            raise httpx.ReadError("upstream interrupted")

    async def aclose(self):
        await asyncio.sleep(0)
        self.closed = True


def _spec(model_id: str, modality: Modality) -> ModelSpec:
    return ModelSpec(
        id=model_id,
        name=f"{model_id} · MLX · Splash",
        modality=modality,
        engine="mock",
        path=Path("/tmp/model"),
        est_ram_gb=4.0,
        tier=ResidencyTier.WARM,
        requires_external_ssd=False,
    )


def _sse(payload: dict) -> bytes:
    return f"data: {json.dumps(payload)}\n\n".encode()


def test_stream_meter_prefill_filtering_and_chunk_splitting():
    clock = FakeClock(10.0)
    meter = StreamMeter(streaming=True, clock=clock)
    meter.start()

    # Empty frames (Splash keepalive, role-only opener, prompt_progress, malformed JSON) stay in prefill.
    clock.advance(0.6)
    noise = (
        b": keepalive\n\n"
        + _sse({"choices": [{"delta": {"role": "assistant", "content": ""}}]})
        + _sse({"choices": [{"delta": {}}], "prompt_progress": {"processed": 512, "total": 1024}})
        + _sse({"choices": [{"delta": {}}]})
        + _sse({"choices": [{"delta": {"tool_calls": [{"index": 0, "function": {"name": "read", "arguments": ""}}]}}]})
        + b"data: {not-valid-json\n\n"
    )
    meter.feed_bytes(noise)
    snap = meter.snapshot()
    assert snap["phase"] == "prefill"
    assert snap["tok_per_sec"] is None
    assert snap["output_tokens"] == 0
    assert snap["elapsed_ms"] == pytest.approx(600.0)

    # Split a valid reasoning_content SSE frame across 3 arbitrary byte chunks using CRLF.
    clock.advance(0.4)  # t = 11.0 -> first token (TTFT = 1000ms)
    frame1 = b'data: {"choices":[{"delta":{"reasoning_content":"step"}}]}\r\n\r\n'
    meter.feed_bytes(frame1[:11])
    assert meter.snapshot()["phase"] == "prefill"
    meter.feed_bytes(frame1[11:37])
    assert meter.snapshot()["phase"] == "prefill"
    meter.feed_bytes(frame1[37:])

    snap = meter.snapshot()
    assert snap["phase"] == "generating"
    assert snap["ttft_ms"] == pytest.approx(1000.0)
    assert snap["output_tokens"] == 1
    assert snap["tok_per_sec"] is None  # < 0.25s and < 2 deltas

    # Second delta before 0.25s still suppresses noisy spike.
    clock.advance(0.1)
    meter.feed_bytes(_sse({"choices": [{"delta": {"content": "A"}}]}))
    assert meter.snapshot()["tok_per_sec"] is None

    # Tool-call argument delta after >= 0.25s yields sliding-window rate.
    clock.advance(0.3)  # elapsed since first = 0.4s, post-first deltas = 2 -> 5.0 tok/s
    meter.feed_bytes(_sse({"choices": [{"delta": {"tool_calls": [{"index": 0, "function": {"arguments": "{}"}}]}}]}))
    snap = meter.snapshot()
    assert snap["tok_per_sec"] == pytest.approx(5.0)
    assert snap["estimated"] is True
    assert snap["output_tokens"] == 3


def test_stream_meter_sliding_window_adapts_to_rate_change():
    clock = FakeClock(0.0)
    meter = StreamMeter(streaming=True, clock=clock, window_sec=2.5)
    meter.start()
    clock.advance(0.5)
    # First token at t = 0.5
    meter.feed_bytes(_sse({"choices": [{"delta": {"content": "0"}}]}))
    # 50 deltas over 1.0s (50 tok/s)
    for i in range(50):
        clock.advance(0.02)
        meter.feed_bytes(_sse({"choices": [{"delta": {"content": str(i)}}]}))
    assert meter.snapshot()["tok_per_sec"] == pytest.approx(50.0, abs=0.2)

    # Slow down to 10 tok/s for 3.0s (> 2.5s window)
    for i in range(30):
        clock.advance(0.1)
        meter.feed_bytes(_sse({"choices": [{"delta": {"content": f"s{i}"}}]}))
    assert meter.snapshot()["tok_per_sec"] == pytest.approx(10.0, abs=0.5)


def test_stream_meter_calibrates_timings_and_omlx_usage_and_fallback():
    # 1. Splash / Strata / llama.cpp timings.predicted_per_second takes priority.
    clock = FakeClock(0.0)
    splash = StreamMeter(streaming=True, clock=clock)
    splash.start()
    clock.advance(0.5)
    splash.feed_bytes(_sse({"choices": [{"delta": {"content": "hi"}}]}))
    clock.advance(0.5)
    splash.feed_bytes(_sse({
        "choices": [{"delta": {}, "finish_reason": "stop"}],
        "timings": {"predicted_n": 42, "predicted_ms": 840.0, "predicted_per_second": 51.37},
    }))
    splash.mark_completed()
    fin = splash.finish(ok=True)
    assert fin["tok_per_sec"] == pytest.approx(51.4)
    assert fin["output_tokens"] == 42
    assert fin["estimated"] is False
    assert fin["ttft_ms"] == pytest.approx(500.0)

    # 2. oMLX with stream_options.include_usage: generation_tokens_per_second.
    clock2 = FakeClock(0.0)
    omlx_usage = StreamMeter(streaming=True, clock=clock2)
    omlx_usage.start()
    clock2.advance(0.3)
    omlx_usage.feed_bytes(_sse({"choices": [{"delta": {"content": "a"}}]}))
    clock2.advance(0.7)
    omlx_usage.feed_bytes(_sse({
        "choices": [],
        "usage": {
            "prompt_tokens": 100,
            "completion_tokens": 35,
            "generation_tokens_per_second": 48.24,
            "time_to_first_token": 0.3,
        },
    }))
    omlx_usage.mark_completed()
    fin2 = omlx_usage.finish(ok=True)
    assert fin2["tok_per_sec"] == pytest.approx(48.2)
    assert fin2["output_tokens"] == 35
    assert fin2["estimated"] is False

    # 3. Usage completion_tokens without timings or generation_tokens_per_second.
    clock3 = FakeClock(0.0)
    usage_only = StreamMeter(streaming=True, clock=clock3)
    usage_only.start()
    clock3.advance(0.2)
    usage_only.feed_bytes(_sse({"choices": [{"delta": {"content": "a"}}]}))
    clock3.advance(0.5)
    usage_only.feed_bytes(_sse({"choices": [], "usage": {"completion_tokens": 20}}))
    usage_only.mark_completed()
    fin3 = usage_only.finish(ok=True)
    assert fin3["tok_per_sec"] == pytest.approx(40.0)
    assert fin3["output_tokens"] == 20
    assert fin3["estimated"] is False

    # 4. oMLX without include_usage (no usage, no timings) falls back to delta_count / (t_end - t_first).
    clock4 = FakeClock(0.0)
    omlx_plain = StreamMeter(streaming=True, clock=clock4)
    omlx_plain.start()
    clock4.advance(0.4)
    for _ in range(10):
        omlx_plain.feed_bytes(_sse({"choices": [{"delta": {"content": "x"}}]}))
        clock4.advance(0.05)  # total decode span = 0.5s
    omlx_plain.mark_completed()
    fin4 = omlx_plain.finish(ok=True)
    assert fin4["tok_per_sec"] == pytest.approx(20.0)
    assert fin4["output_tokens"] == 10
    assert fin4["estimated"] is True


def test_non_streaming_llm_and_modality_exclusion_and_persistence():
    clock = FakeClock(0.0)
    mono = FakeClock(1000.0)
    board = ActivityBoard(clock=clock, mono_clock=mono)
    llm = _spec("splash-qwen3.8-27b-4bit", Modality.LLM)
    decision = _spec("laya-mlx-systemone", Modality.DECISION)
    ocr = _spec("glm-ocr", Modality.OCR)

    with board.track(llm, {"messages": [{"role": "user", "content": "hi"}]}, streaming=False) as row:
        row["state"] = "running"
        meter = board.start_meter(row["id"])
        assert meter is not None
        clock.advance(0.5)
        live = board.snapshot([])["active"][0]["metrics"]
        assert live["phase"] == "generating"
        assert live["streaming"] is False
        assert live["tok_per_sec"] is None
        assert live["elapsed_ms"] == pytest.approx(500.0)
        clock.advance(1.5)
        meter.observe_response({
            "choices": [{"message": {"role": "assistant", "content": "ok"}}],
            "usage": {"prompt_tokens": 50, "completion_tokens": 100},
            "timings": {"predicted_n": 100, "predicted_per_second": 62.5, "prompt_ms": 180.0},
        })

    snap = board.snapshot([])
    assert snap["last_generation"] is not None
    assert snap["last_generation"]["model_id"] == llm.id
    assert snap["last_generation"]["tok_per_sec"] == pytest.approx(62.5)
    assert snap["last_generation"]["output_tokens"] == 100
    assert snap["last_generation"]["ttft_ms"] == pytest.approx(180.0)
    assert snap["last_generation"]["estimated"] is False

    # Decision and OCR tasks do not create meters and never overwrite last_generation.
    for other in (decision, ocr):
        with board.track(other, {}, streaming=False) as row:
            row["state"] = "running"
            assert board.start_meter(row["id"]) is None
            active_item = board.snapshot([])["active"][0]
            assert active_item["modality"] == str(other.modality)
            assert "metrics" not in active_item

    # Advance monotonic clock past recent's 90s TTL -> recent expires, last_generation persists.
    mono.advance(120.0)
    expired = board.snapshot([])
    assert expired["recent"] == []
    assert expired["last_generation"] is not None
    assert expired["last_generation"]["model_id"] == llm.id
    assert expired["last_generation"]["tok_per_sec"] == pytest.approx(62.5)


async def test_gateway_streaming_metrics_concurrency_and_disconnect(config, catalog, guard, memory, transport):
    registry = AdapterRegistry()
    registry.register(StreamingStub(config.storage))
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    await app.state.jobs.init()

    clock = FakeClock(50.0)
    app.state.scheduler.activity._clock = clock

    ev_a_prefill = asyncio.Event()
    ev_a_done = asyncio.Event()
    ev_b_done = asyncio.Event()

    chunk_a1 = _sse({"choices": [{"delta": {"content": "hello"}}]})
    chunk_a2 = _sse({"choices": [{"delta": {"content": " world"}}]})
    chunk_a_end = _sse({
        "choices": [{"delta": {}, "finish_reason": "stop"}],
        "timings": {"predicted_n": 24, "predicted_per_second": 44.6},
    })
    chunk_b1 = _sse({"choices": [{"delta": {"content": "foo"}}]})
    chunk_b2 = _sse({"choices": [{"delta": {"content": "bar"}}]})
    done = b"data: [DONE]\n\n"

    stream_a = ControlledByteStream([
        ev_a_prefill,
        lambda: clock.advance(0.8),
        chunk_a1,
        lambda: clock.advance(0.3),
        chunk_a2,
        ev_a_done,
        chunk_a_end,
        done,
    ])
    stream_b = ControlledByteStream([
        chunk_b1,
        lambda: clock.advance(0.4),
        chunk_b2,
        ev_b_done,
    ])  # Intentional EOF without [DONE] -> IncompleteStream

    stream_c = ControlledByteStream([chunk_b1, asyncio.Event()])

    req_index = 0

    async def upstream(request):
        nonlocal req_index
        req_index += 1
        stream = (stream_a, stream_b, stream_c)[req_index - 1]
        return httpx.Response(200, headers={"Content-Type": "text/event-stream"}, stream=stream)

    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    transport(upstream)

    async with client:
        task_a = asyncio.create_task(client.post(
            "/v1/chat/completions",
            headers={"X-Tarmac-Source": "orca-pi"},
            json={"model": "warm-a", "messages": [{"role": "user", "content": "one"}], "stream": True},
        ))
        # Wait until task_a is running in prefill phase.
        for _ in range(50):
            act = (await client.get("/api/activity")).json()
            if act["active"] and act["active"][0]["state"] == "running":
                break
            await asyncio.sleep(0.01)

        act_prefill = (await client.get("/api/activity")).json()
        assert act_prefill["active"][0]["modality"] == "llm"
        assert act_prefill["active"][0]["metrics"]["phase"] == "prefill"

        # Start concurrent task_b while task_a transitions to generating.
        ev_a_prefill.set()
        task_b = asyncio.create_task(client.post(
            "/v1/chat/completions",
            headers={"X-Tarmac-Source": "pi"},
            json={"model": "warm-a", "messages": [{"role": "user", "content": "two"}], "stream": True},
        ))
        for _ in range(50):
            act = (await client.get("/api/activity")).json()
            if (
                len(act["active"]) == 2
                and all((r.get("metrics") or {}).get("output_tokens", 0) >= 2 for r in act["active"])
            ):
                break
            await asyncio.sleep(0.01)

        act_both = (await client.get("/api/activity")).json()
        assert len(act_both["active"]) == 2
        by_source = {r["source"]: r for r in act_both["active"]}
        assert by_source["orca-pi"]["metrics"]["phase"] == "generating"
        assert by_source["orca-pi"]["metrics"]["tok_per_sec"] is not None
        assert by_source["pi"]["metrics"]["phase"] == "generating"
        assert by_source["orca-pi"]["id"] != by_source["pi"]["id"]

        # Finish task_a cleanly and verify exact wire bytes are untouched.
        ev_a_done.set()
        resp_a = await task_a
        assert resp_a.status_code == 200
        assert resp_a.content == chunk_a1 + chunk_a2 + chunk_a_end + done

        after_a = (await client.get("/api/activity")).json()
        assert after_a["last_generation"]["tok_per_sec"] == pytest.approx(44.6)
        assert after_a["last_generation"]["output_tokens"] == 24
        assert after_a["last_generation"]["estimated"] is False

        # Finish task_b with IncompleteStream (missing [DONE]): must NOT overwrite last_generation.
        ev_b_done.set()
        await task_b
        after_b = (await client.get("/api/activity")).json()
        assert after_b["active"] == []
        assert after_b["last_generation"]["tok_per_sec"] == pytest.approx(44.6)
        assert after_b["last_generation"]["output_tokens"] == 24

    # Also verify cancelled/disconnected stream cleans up and does not touch last_generation.
    async with app.state.scheduler.stream_invoke(InvokeRequest(model_id="warm-a", payload={"messages": []})) as body:
        assert await anext(body) == chunk_b1
    # Closing early without completing must leave active empty and preserve last_generation.
    final = app.state.scheduler.activity.snapshot([])
    assert final["active"] == []
    assert final["last_generation"]["tok_per_sec"] == pytest.approx(44.6)


def test_short_reply_and_coalesced_deltas_avoid_calibration_spike():
    # 1. Single-token streaming reply with usage.completion_tokens=1 must use wall_span, not 1ms spike.
    clock1 = FakeClock(0.0)
    one_tok = StreamMeter(streaming=True, clock=clock1)
    one_tok.start()
    clock1.advance(0.5)
    one_tok.feed_bytes(_sse({"choices": [{"delta": {"content": "ok"}}]}))
    one_tok.feed_bytes(_sse({"choices": [], "usage": {"completion_tokens": 1}}))
    one_tok.mark_completed()
    fin1 = one_tok.finish(ok=True)
    assert fin1["tok_per_sec"] == pytest.approx(2.0)
    assert fin1["output_tokens"] == 1
    assert fin1["estimated"] is False

    # 2. Coalesced packet with multiple deltas (decode_span < 0.05s) falls back to wall_span.
    clock2 = FakeClock(0.0)
    coalesced = StreamMeter(streaming=True, clock=clock2)
    coalesced.start()
    clock2.advance(0.5)
    coalesced.feed_bytes(
        _sse({"choices": [{"delta": {"content": "a"}}]})
        + _sse({"choices": [{"delta": {"content": "b"}}]})
        + _sse({"choices": [{"delta": {"content": "c"}}]})
    )
    clock2.advance(0.01)  # decode_span = 10ms < 50ms, wall_span = 0.51s
    coalesced.mark_completed()
    fin2 = coalesced.finish(ok=True)
    assert fin2["tok_per_sec"] == pytest.approx(round(3 / 0.51, 1))
    assert fin2["estimated"] is True

    # 3. Ultra-short wall_span < 0.01s returns None and never pollutes ActivityBoard.last_generation.
    clock3 = FakeClock(0.0)
    board = ActivityBoard(clock=clock3)
    llm = _spec("splash-qwen3.8-27b-4bit", Modality.LLM)
    with board.track(llm, {"messages": [{"role": "user", "content": "hi"}]}, streaming=True) as row:
        row["state"] = "running"
        meter = board.start_meter(row["id"])
        assert meter is not None
        clock3.advance(0.002)
        meter.feed_bytes(_sse({"choices": [{"delta": {"content": "a"}}]}))
        clock3.advance(0.002)
        meter.feed_bytes(_sse({"choices": [{"delta": {"content": "b"}}]}))
        meter.feed_bytes(_sse({"choices": [], "usage": {"completion_tokens": 2}}))
        meter.mark_completed()
    snap = board.snapshot([])
    assert snap["recent"][0]["metrics"]["tok_per_sec"] is None
    assert snap["last_generation"] is None


def test_single_chunk_oversized_sse_line_is_dropped_and_next_line_parses():
    clock = FakeClock(0.0)
    meter = StreamMeter(streaming=True, clock=clock)
    meter.start()
    clock.advance(0.5)
    oversized_text = "x" * (_MAX_SSE_LINE_BYTES + 128)
    oversized_line = f'data: {{"choices":[{{"delta":{{"content":"{oversized_text}"}}}}]}}\n'.encode()
    valid_next = _sse({"choices": [{"delta": {"content": "after-oversized"}}]})
    # Feed both lines in a single chunk while self._buf is empty.
    meter.feed_bytes(oversized_line + valid_next)
    snap = meter.snapshot()
    assert snap["phase"] == "generating"
    assert snap["output_tokens"] == 1

