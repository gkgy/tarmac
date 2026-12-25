import copy
import json
from pathlib import Path
from unittest.mock import AsyncMock

import httpx
import pytest

from tarmac.adapters._chat import ChatAdapter, ChatServer
from tarmac.adapters.registry import AdapterRegistry
from tarmac.core.tool_guard import TOOL_LOOP_HEADER, apply_tool_loop_guard
from tarmac.gateway.app import create_app
from tarmac.models import Modality, ModelCatalog, ModelSpec, ResidencyTier

_SAMPLE_TOOLS = [
    {
        "type": "function",
        "function": {
            "name": "read_file",
            "parameters": {"type": "object", "properties": {"path": {"type": "string"}}},
        },
    }
]


class _FakeClock:
    def __init__(self, start: float = 100.0):
        self.now = start

    def __call__(self) -> float:
        return self.now

    def advance(self, seconds: float) -> float:
        self.now += seconds
        return self.now


class _InspectChatAdapter(ChatAdapter):
    name = "mock_chat"

    async def start(self, model: ModelSpec) -> None:
        self._servers[model.id] = ChatServer("http://127.0.0.1:19199", model.id)


def _tool_turn(call_id: str, name: str, arguments: str, tool_content: object = "ENOENT: file not found") -> list[dict]:
    return [
        {
            "role": "assistant",
            "content": None,
            "tool_calls": [
                {"id": call_id, "type": "function", "function": {"name": name, "arguments": arguments}},
            ],
        },
        {
            "role": "tool",
            "tool_call_id": call_id,
            "content": tool_content,
        },
    ]


def _agent_auto_catalog(tmp_path: Path) -> ModelCatalog:
    agent = ModelSpec(
        id="deepseek-v4.1-k158-agent",
        name="DeepSeek V4.1 K158 Agent · IQ1_S · llama.cpp",
        modality=Modality.LLM,
        engine="mock_chat",
        path=tmp_path / "agent",
        est_ram_gb=50.5,
        tier=ResidencyTier.EXCLUSIVE,
        idle_ttl_sec=300,
        requires_external_ssd=False,
        engine_config={"context_size": 65536, "working_context": 65536, "max_output_tokens": 4096, "reasoning": True},
    )
    zh = ModelSpec(
        id="deepseek-v4.1-k158-zh",
        name="DeepSeek V4.1 K158 中文 · IQ1_S · llama.cpp",
        modality=Modality.LLM,
        engine="mock_chat",
        path=tmp_path / "zh",
        est_ram_gb=50.5,
        tier=ResidencyTier.EXCLUSIVE,
        idle_ttl_sec=300,
        requires_external_ssd=False,
        engine_config={"context_size": 65536, "working_context": 65536, "max_output_tokens": 4096, "reasoning": False},
    )
    auto = ModelSpec(
        id="deepseek-v4.1-auto",
        name="DeepSeek V4.1 智能路由 · Auto",
        modality=Modality.LLM,
        engine="auto_route",
        path=tmp_path,
        est_ram_gb=50.5,
        tier=ResidencyTier.EXCLUSIVE,
        idle_ttl_sec=300,
        requires_external_ssd=False,
        engine_config={
            "context_size": 65536,
            "working_context": 65536,
            "max_output_tokens": 4096,
            "reasoning": True,
            "targets": {"zh": "deepseek-v4.1-k158-zh"},
            "tools_target": "deepseek-v4.1-k158-agent",
            "default_target": "deepseek-v4.1-k158-zh",
            "classifier_model": "laya-mlx-systemone",
        },
    )
    return ModelCatalog(models=[auto, agent, zh])


def test_tool_guard_streak_below_two_is_zero_copy_passthrough():
    # streak == 1
    payload_1 = {
        "messages": [
            {"role": "user", "content": "read foo.py"},
            *_tool_turn("c1", "read_file", '{"path": "foo.py"}'),
        ],
        "tools": _SAMPLE_TOOLS,
        "tool_choice": "auto",
    }
    out_1, headers_1 = apply_tool_loop_guard(payload_1)
    assert out_1 is payload_1
    assert headers_1 == {}

    # Different final tool call breaks earlier streak -> streak == 1
    payload_broken = {
        "messages": [
            {"role": "user", "content": "read files"},
            *_tool_turn("c1", "read_file", '{"path": "a.py"}'),
            *_tool_turn("c2", "read_file", '{"path": "a.py"}'),
            *_tool_turn("c3", "read_file", '{"path": "b.py"}'),
        ],
        "tools": _SAMPLE_TOOLS,
    }
    out_broken, headers_broken = apply_tool_loop_guard(payload_broken)
    assert out_broken is payload_broken
    assert headers_broken == {}

    # Trailing user message resets trailing loop detection -> streak == 0
    payload_user_tail = {
        "messages": [
            {"role": "user", "content": "read"},
            *_tool_turn("c1", "read_file", '{"path": "a.py"}'),
            *_tool_turn("c2", "read_file", '{"path": "a.py"}'),
            {"role": "user", "content": "try something else"},
        ],
        "tools": _SAMPLE_TOOLS,
    }
    out_tail, headers_tail = apply_tool_loop_guard(payload_user_tail)
    assert out_tail is payload_user_tail
    assert headers_tail == {}

    # No tools or tool_choice="none" -> untouched
    payload_no_tools = {"messages": payload_1["messages"] + _tool_turn("c2", "read_file", '{"path": "foo.py"}')}
    out_nt, headers_nt = apply_tool_loop_guard(payload_no_tools)
    assert out_nt is payload_no_tools
    assert headers_nt == {}

    payload_choice_none = {**payload_no_tools, "tools": _SAMPLE_TOOLS, "tool_choice": "none"}
    out_cn, headers_cn = apply_tool_loop_guard(payload_choice_none)
    assert out_cn is payload_choice_none
    assert headers_cn == {}


def test_tool_guard_streak_two_nudge_str_and_list_content_without_mutation():
    # 1. str content + different JSON key ordering & whitespace still matches canonical signature
    payload_str = {
        "messages": [
            {"role": "user", "content": "read"},
            *_tool_turn("c1", "read_file", '{"b": 2, "a": 1}', "error: missing"),
            *_tool_turn("c2", "read_file", '{"a":1,"b":2}', "error: missing"),
        ],
        "tools": _SAMPLE_TOOLS,
        "tool_choice": "auto",
    }
    snapshot_str = copy.deepcopy(payload_str)

    guarded_str, headers_str = apply_tool_loop_guard(payload_str)
    assert headers_str == {TOOL_LOOP_HEADER: "nudge"}
    assert guarded_str is not payload_str
    assert payload_str == snapshot_str  # Zero in-place mutation!
    assert guarded_str["tools"] == _SAMPLE_TOOLS
    assert guarded_str["tool_choice"] == "auto"
    assert len(guarded_str["messages"]) == len(payload_str["messages"])  # Never appends a synthetic system role
    assert guarded_str["messages"][-1]["role"] == "tool"
    assert "[Tarmac Tool-Loop Guard]:" in guarded_str["messages"][-1]["content"]
    assert "2 times in a row" in guarded_str["messages"][-1]["content"]
    assert guarded_str["messages"][-1]["content"].startswith("error: missing\n\n")

    # 2. list multimodal content (text part + image part) + malformed JSON fallback
    payload_list = {
        "messages": [
            {"role": "user", "content": "inspect"},
            *_tool_turn("c1", "shell", "  ls /missing  ", [{"type": "text", "text": "exit 1"}]),
            *_tool_turn("c2", "shell", "ls /missing", [{"type": "text", "text": "exit 1"}]),
        ],
        "tools": _SAMPLE_TOOLS,
    }
    snapshot_list = copy.deepcopy(payload_list)

    guarded_list, headers_list = apply_tool_loop_guard(payload_list)
    assert headers_list == {TOOL_LOOP_HEADER: "nudge"}
    assert payload_list == snapshot_list  # Original list & nested dict untouched!
    assert guarded_list["messages"][-1]["content"] is not payload_list["messages"][-1]["content"]
    assert guarded_list["messages"][-1]["content"][0] is not payload_list["messages"][-1]["content"][0]
    assert guarded_list["messages"][-1]["content"][0]["text"].startswith("exit 1\n\n[Tarmac Tool-Loop Guard]:")

    # 3. list ending with non-text block (image_url) appends a new text part cleanly
    payload_img = {
        "messages": [
            {"role": "user", "content": "screenshot"},
            *_tool_turn("c1", "snap", "{}", [{"type": "image_url", "image_url": {"url": "data:image/png;base64,AA"}}]),
            *_tool_turn("c2", "snap", "{}", [{"type": "image_url", "image_url": {"url": "data:image/png;base64,AA"}}]),
        ],
        "tools": _SAMPLE_TOOLS,
    }
    snapshot_img = copy.deepcopy(payload_img)
    guarded_img, headers_img = apply_tool_loop_guard(payload_img)
    assert headers_img == {TOOL_LOOP_HEADER: "nudge"}
    assert payload_img == snapshot_img
    assert len(guarded_img["messages"][-1]["content"]) == 2
    assert guarded_img["messages"][-1]["content"][1]["type"] == "text"
    assert "[Tarmac Tool-Loop Guard]:" in guarded_img["messages"][-1]["content"][1]["text"]


def test_tool_guard_parallel_tool_calls_and_streak_three_plus_break():
    parallel_calls = [
        {"id": "p1", "type": "function", "function": {"name": "read_file", "arguments": '{"path":"a.py"}'}},
        {"id": "p2", "type": "function", "function": {"name": "read_file", "arguments": '{"path":"b.py"}'}},
    ]
    turn = [
        {"role": "assistant", "content": None, "tool_calls": parallel_calls},
        {"role": "tool", "tool_call_id": "p1", "content": "err a"},
        {"role": "tool", "tool_call_id": "p2", "content": "err b"},
    ]
    payload = {
        "messages": [{"role": "user", "content": "read both"}, *copy.deepcopy(turn), *copy.deepcopy(turn), *copy.deepcopy(turn)],
        "tools": _SAMPLE_TOOLS,
        "tool_choice": "auto",
        "parallel_tool_calls": True,
    }
    snapshot = copy.deepcopy(payload)

    guarded, headers = apply_tool_loop_guard(payload)
    assert headers == {TOOL_LOOP_HEADER: "break"}
    assert payload == snapshot  # Original untouched
    assert "tools" not in guarded
    assert "tool_choice" not in guarded
    assert "parallel_tool_calls" not in guarded
    assert guarded["messages"][-1]["role"] == "tool"
    assert "3 times in a row" in guarded["messages"][-1]["content"]
    assert "tools are disabled" in guarded["messages"][-1]["content"]

    # streak == 4 also breaks cleanly and reports 4 times
    payload_4 = {**payload, "messages": [*payload["messages"], *copy.deepcopy(turn)]}
    guarded_4, headers_4 = apply_tool_loop_guard(payload_4)
    assert headers_4 == {TOOL_LOOP_HEADER: "break"}
    assert "tools" not in guarded_4
    assert "4 times in a row" in guarded_4["messages"][-1]["content"]

    # Disabled guard switch bypasses completely
    out_off, headers_off = apply_tool_loop_guard(payload, enabled=False)
    assert out_off is payload
    assert headers_off == {}


async def test_gateway_tool_loop_guard_streaming_and_non_streaming_with_auto_route_and_metering(
    config, tmp_path, guard, memory, transport, monkeypatch,
):
    cat = _agent_auto_catalog(tmp_path)
    reg = AdapterRegistry()
    reg.register(_InspectChatAdapter(config.storage))
    app = create_app(config, cat, reg, lambda: memory, guard, start_worker=False)
    monkeypatch.setattr(app.state.scheduler, "external_services", AsyncMock(return_value=[]))
    clock = _FakeClock(50.0)
    app.state.scheduler.activity._clock = clock
    await app.state.jobs.init()

    forwarded_payloads: list[dict] = []
    sse_bytes = (
        f"data: {json.dumps({'choices': [{'delta': {'content': 'Stopped looping and answering directly.'}}]})}\n\n"
        f"data: {json.dumps({'choices': [{'delta': {}, 'finish_reason': 'stop'}], 'timings': {'predicted_n': 18, 'predicted_per_second': 33.2}})}\n\n"
        "data: [DONE]\n\n"
    ).encode()

    async def upstream(req: httpx.Request) -> httpx.Response:
        # Jev classifier must NEVER be called for active tool requests
        assert req.url.path == "/v1/chat/completions"
        body = json.loads(req.content)
        forwarded_payloads.append(body)
        clock.advance(0.4)
        if body.get("stream"):
            return httpx.Response(200, headers={"Content-Type": "text/event-stream"}, content=sse_bytes)
        return httpx.Response(200, json={
            "id": "chatcmpl-agent-1",
            "object": "chat.completion",
            "model": body["model"],
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "Direct text answer"}, "finish_reason": "stop"}],
            "usage": {"prompt_tokens": 120, "completion_tokens": 15},
            "timings": {"predicted_n": 15, "predicted_per_second": 31.5, "prompt_ms": 40.0},
        })

    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    transport(upstream)
    base_messages = [
        {"role": "user", "content": "check missing.txt"},
        *_tool_turn("c1", "read_file", '{"path":"missing.txt"}', "No such file"),
    ]
    nudge_messages = [*base_messages, *_tool_turn("c2", "read_file", '{"path":"missing.txt"}', "No such file")]
    break_messages = [*nudge_messages, *_tool_turn("c3", "read_file", '{"path":"missing.txt"}', "No such file")]

    async with client:
        # 1. streak == 1 -> no guard header, tools intact, routed to k158-agent
        r1 = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": base_messages,
            "tools": _SAMPLE_TOOLS,
            "tool_choice": "auto",
            "stream": False,
        })
        assert r1.status_code == 200
        assert r1.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-agent"
        assert r1.headers["x-tarmac-route-reason"] == "tools:agent"
        assert "x-tarmac-tool-loop-guard" not in r1.headers
        assert forwarded_payloads[-1]["tools"] == _SAMPLE_TOOLS
        assert "[Tarmac Tool-Loop Guard]" not in forwarded_payloads[-1]["messages"][-1]["content"]

        # 2. streak == 2 (non-streaming) -> nudge header + auto_route headers + tools kept + last_generation preserved
        r2 = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": nudge_messages,
            "tools": _SAMPLE_TOOLS,
            "tool_choice": "auto",
            "stream": False,
        })
        assert r2.status_code == 200
        assert r2.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-agent"
        assert r2.headers["x-tarmac-route-reason"] == "tools:agent"
        assert r2.headers["x-tarmac-tool-loop-guard"] == "nudge"
        assert forwarded_payloads[-1]["tools"] == _SAMPLE_TOOLS
        assert "[Tarmac Tool-Loop Guard]:" in forwarded_payloads[-1]["messages"][-1]["content"]
        act_json = (await client.get("/api/activity")).json()
        assert act_json["last_generation"]["model_id"] == "deepseek-v4.1-k158-agent"
        assert act_json["last_generation"]["tok_per_sec"] == pytest.approx(31.5)

        # 3. streak == 3 (streaming) -> STILL routed to k158-agent, break header, tools stripped, last_generation preserved
        r3 = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": break_messages,
            "tools": _SAMPLE_TOOLS,
            "tool_choice": "auto",
            "stream": True,
        })
        assert r3.status_code == 200
        assert r3.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-agent"
        assert r3.headers["x-tarmac-route-reason"] == "tools:agent"
        assert r3.headers["x-tarmac-tool-loop-guard"] == "break"
        assert r3.content == sse_bytes
        assert forwarded_payloads[-1]["model"] == "deepseek-v4.1-k158-agent"
        assert "tools" not in forwarded_payloads[-1]
        assert "tool_choice" not in forwarded_payloads[-1]
        assert "tools are disabled" in forwarded_payloads[-1]["messages"][-1]["content"]
        act_stream = (await client.get("/api/activity")).json()
        assert act_stream["last_generation"]["model_id"] == "deepseek-v4.1-k158-agent"
        assert act_stream["last_generation"]["tok_per_sec"] == pytest.approx(33.2)
        assert act_stream["last_generation"]["output_tokens"] == 18

        # 4. streak == 2 (streaming) -> nudge header also present on SSE streaming response
        r4 = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": nudge_messages,
            "tools": _SAMPLE_TOOLS,
            "stream": True,
        })
        assert r4.status_code == 200
        assert r4.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-agent"
        assert r4.headers["x-tarmac-route-reason"] == "tools:agent"
        assert r4.headers["x-tarmac-tool-loop-guard"] == "nudge"
        assert r4.content == sse_bytes

        # 5. streak == 3 (non-streaming) -> break header + tools stripped on JSON response too
        r5 = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": break_messages,
            "tools": _SAMPLE_TOOLS,
            "tool_choice": "auto",
            "stream": False,
        })
        assert r5.status_code == 200
        assert r5.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-agent"
        assert r5.headers["x-tarmac-route-reason"] == "tools:agent"
        assert r5.headers["x-tarmac-tool-loop-guard"] == "break"
        assert "tools" not in forwarded_payloads[-1]
        assert "tool_choice" not in forwarded_payloads[-1]


async def test_gateway_tool_loop_guard_disabled_via_config(
    config, tmp_path, guard, memory, transport, monkeypatch,
):
    disabled_cfg = config.model_copy(update={"tool_loop_guard": False})
    cat = _agent_auto_catalog(tmp_path)
    reg = AdapterRegistry()
    reg.register(_InspectChatAdapter(disabled_cfg.storage))
    app = create_app(disabled_cfg, cat, reg, lambda: memory, guard, start_worker=False)
    monkeypatch.setattr(app.state.scheduler, "external_services", AsyncMock(return_value=[]))
    await app.state.jobs.init()

    seen: list[dict] = []

    async def upstream(req: httpx.Request) -> httpx.Response:
        seen.append(json.loads(req.content))
        return httpx.Response(200, json={
            "id": "chatcmpl-off",
            "object": "chat.completion",
            "model": "deepseek-v4.1-k158-agent",
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "ok"}, "finish_reason": "stop"}],
        })

    break_messages = [
        {"role": "user", "content": "loop"},
        *_tool_turn("c1", "read_file", '{"path":"x"}'),
        *_tool_turn("c2", "read_file", '{"path":"x"}'),
        *_tool_turn("c3", "read_file", '{"path":"x"}'),
    ]
    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    transport(upstream)
    async with client:
        res = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": break_messages,
            "tools": _SAMPLE_TOOLS,
            "tool_choice": "auto",
        })
        assert res.status_code == 200
        assert res.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-agent"
        assert res.headers["x-tarmac-route-reason"] == "tools:agent"
        assert "x-tarmac-tool-loop-guard" not in res.headers
        assert seen[0]["tools"] == _SAMPLE_TOOLS
        assert seen[0]["tool_choice"] == "auto"
        assert "[Tarmac Tool-Loop Guard]" not in seen[0]["messages"][-1]["content"]
