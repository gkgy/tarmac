import json
from contextlib import nullcontext
from pathlib import Path
from unittest.mock import AsyncMock

import httpx
import pytest

from tarmac.adapters._chat import ChatAdapter, ChatServer
from tarmac.adapters.llama_cpp import LlamaCppAdapter, validate_server_bin
from tarmac.adapters.mock import MockAdapter
from tarmac.adapters.registry import AdapterRegistry
from tarmac.config import load_model_catalog, load_tarmac_config
from tarmac.core import upgrades
from tarmac.core.auto_router import extract_last_user_text, resolve_classifier_url
from tarmac.core.external import ExternalServiceStatus
from tarmac.core.parameters import client_model_capabilities
from tarmac.core.scheduler import (
    AdapterOperationError,
    MemoryBudgetError,
    MemoryLeaseScheduler,
)
from tarmac.gateway.app import create_app
from tarmac.models import Modality, ModelCatalog, ModelSpec, ResidencyTier
from tarmac.registry import branding, connect, consistency

REPO_ROOT = Path(__file__).resolve().parents[1]
REPO_MODELS_YAML = REPO_ROOT / "config/models.yaml"
REPO_TARMAC_YAML = REPO_ROOT / "config/tarmac.yaml"


class _FakeClock:
    def __init__(self, start: float = 100.0):
        self.now = start

    def __call__(self) -> float:
        return self.now

    def advance(self, seconds: float) -> float:
        self.now += seconds
        return self.now


class _SpeedChatAdapter(ChatAdapter):
    name = "mock_chat"

    async def start(self, model: ModelSpec) -> None:
        self._servers[model.id] = ChatServer("http://127.0.0.1:19191", model.id)


def _auto_catalog(
    tmp_path: Path,
    *,
    classifier_url: str = "http://127.0.0.1:18088",
    engine: str = "mock",
    tools_target: str | None = None,
) -> ModelCatalog:
    agent_model = ModelSpec(
        id="deepseek-v4.1-k158-agent",
        name="DeepSeek V4.1 K158 Agent · IQ1_S · llama.cpp",
        modality=Modality.LLM,
        engine=engine,
        path=tmp_path / "k158-agent",
        est_ram_gb=50.5,
        tier=ResidencyTier.EXCLUSIVE,
        idle_ttl_sec=300,
        requires_external_ssd=False,
        engine_config={
            "context_size": 65536,
            "working_context": 65536,
            "max_output_tokens": 4096,
            "request_defaults": {
                "max_tokens": 4096,
                "repeat_penalty": 1.08,
                "chat_template_kwargs": {"enable_thinking": True},
            },
            "reasoning": True,
        },
    )
    code_model = ModelSpec(
        id="deepseek-v4.1-k140-code",
        name="DeepSeek V4.1 K140 代码 · IQ1_S · llama.cpp",
        modality=Modality.LLM,
        engine=engine,
        path=tmp_path / "k140-code",
        est_ram_gb=50.5,
        tier=ResidencyTier.EXCLUSIVE,
        idle_ttl_sec=300,
        requires_external_ssd=False,
        engine_config={
            "context_size": 65536,
            "working_context": 65536,
            "max_output_tokens": 4096,
            "request_defaults": {"max_tokens": 4096},
            "reasoning": False,
        },
    )
    zh_model = ModelSpec(
        id="deepseek-v4.1-k158-zh",
        name="DeepSeek V4.1 K158 中文 · IQ1_S · llama.cpp",
        modality=Modality.LLM,
        engine=engine,
        path=tmp_path / "k158-zh",
        est_ram_gb=50.5,
        tier=ResidencyTier.EXCLUSIVE,
        idle_ttl_sec=300,
        requires_external_ssd=False,
        engine_config={
            "context_size": 65536,
            "working_context": 65536,
            "max_output_tokens": 4096,
            "request_defaults": {"max_tokens": 4096},
            "reasoning": False,
        },
    )
    auto_cfg: dict = {
        "context_size": 65536,
        "working_context": 65536,
        "max_output_tokens": 4096,
        "request_defaults": {"max_tokens": 4096},
        "reasoning": True,
        "targets": {
            "code": "deepseek-v4.1-k140-code",
            "zh": "deepseek-v4.1-k158-zh",
        },
        "default_target": "deepseek-v4.1-k140-code",
        "classifier_model": "laya-mlx-systemone",
        "switch_min_confidence": 0.45,
        "classifier_timeout_s": 1.0,
    }
    if tools_target is not None:
        auto_cfg["tools_target"] = tools_target
    auto_model = ModelSpec(
        id="deepseek-v4.1-auto",
        name="DeepSeek V4.1 智能路由 · Auto",
        modality=Modality.LLM,
        engine="auto_route",
        path=tmp_path,
        est_ram_gb=50.5,
        tier=ResidencyTier.EXCLUSIVE,
        idle_ttl_sec=300,
        requires_external_ssd=False,
        engine_config=auto_cfg,
    )
    classifier = ModelSpec(
        id="laya-mlx-systemone",
        name="Laya System-One 决策核 · MLX FP16 · Laya",
        modality=Modality.DECISION,
        engine="laya_mlx",
        path=tmp_path / "laya",
        est_ram_gb=0.95,
        tier=ResidencyTier.MICRO,
        idle_ttl_sec=600,
        policy="pinned_coop",
        allocation="pinned_coop",
        requires_external_ssd=False,
        engine_config={"base_url": classifier_url},
    )
    return ModelCatalog(models=[auto_model, agent_model, code_model, zh_model, classifier])


def test_extract_last_user_text_and_lan_classifier_url(tmp_path):
    assert extract_last_user_text([
        {"role": "system", "content": "you are helpful"},
        {"role": "user", "content": "first"},
        {"role": "assistant", "content": "ack"},
        {"role": "user", "content": [{"type": "text", "text": "hello"}, {"type": "image_url", "url": "x"}, {"type": "text", "text": "world"}]},
    ]) == "hello\nworld"
    assert extract_last_user_text([{"role": "system", "content": "only system"}]) == ""

    def _laya(url: str) -> ModelSpec:
        return ModelSpec(
            id="laya-mlx-systemone", name="Laya", modality=Modality.DECISION, engine="laya_mlx",
            path=tmp_path, est_ram_gb=0.95, tier=ResidencyTier.MICRO, requires_external_ssd=False,
            engine_config={"base_url": url},
        )

    assert resolve_classifier_url(_laya("http://127.0.0.1:18088")) == "http://127.0.0.1:18088"
    assert resolve_classifier_url(_laya("http://10.0.3.9:18088/")) == "http://10.0.3.9:18088"
    assert resolve_classifier_url(_laya("http://mac-mini.local:18088")) == "http://mac-mini.local:18088"
    assert resolve_classifier_url(_laya("https://evil.example.com:18088")) is None
    assert resolve_classifier_url(_laya("http://user:pass@127.0.0.1:18088")) is None


async def test_auto_route_jev_classification_and_lan_base_url(
    config, tmp_path, guard, memory, transport, monkeypatch,
):
    cat = _auto_catalog(tmp_path, classifier_url="http://10.0.3.9:18088")
    mock = MockAdapter("mock")
    reg = AdapterRegistry()
    reg.register(mock)
    app = create_app(config, cat, reg, lambda: memory, guard, start_worker=False)
    monkeypatch.setattr(app.state.scheduler, "external_services", AsyncMock(return_value=[]))
    await app.state.jobs.init()

    seen_requests: list[dict] = []

    async def upstream(req: httpx.Request) -> httpx.Response:
        assert str(req.url) == "http://10.0.3.9:18088/v1/systemone"
        body = json.loads(req.content)
        seen_requests.append(body)
        text = body["state"]["user_request"]
        if "Python" in text:
            return httpx.Response(200, json={
                "answers": {"route": {"type": "choice", "choice": "code", "confidence": 0.94}},
            })
        return httpx.Response(200, json={
            "answers": {"route": {"type": "choice", "choice": "zh", "confidence": 0.91}},
        })

    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    transport(upstream)
    async with client:
        res_code = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": [{"type": "text", "text": "写一个 Python 快排"}]}],
        })
        assert res_code.status_code == 200
        assert res_code.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k140-code"
        assert res_code.headers["x-tarmac-route-reason"] == "jev:code:0.94"
        assert "deepseek-v4.1-k140-code" in res_code.json()["choices"][0]["message"]["content"]

        res_zh = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "请帮我写一封典雅的中文感谢信"}],
        })
        assert res_zh.status_code == 200
        assert res_zh.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-zh"
        assert res_zh.headers["x-tarmac-route-reason"] == "jev:zh:0.91"
        assert "deepseek-v4.1-k158-zh" in res_zh.json()["choices"][0]["message"]["content"]

    assert seen_requests[0]["lang"] == "zh"
    assert seen_requests[0]["questions"]["route"]["type"] == "choice"
    assert set(seen_requests[0]["questions"]["route"]["criteria"]) == {"code", "zh"}


async def test_auto_route_sticky_anti_thrash_low_vs_high_confidence(
    config, tmp_path, guard, memory, transport, monkeypatch,
):
    cat = _auto_catalog(tmp_path)
    mock = MockAdapter("mock")
    reg = AdapterRegistry()
    reg.register(mock)
    app = create_app(config, cat, reg, lambda: memory, guard, start_worker=False)
    monkeypatch.setattr(app.state.scheduler, "external_services", AsyncMock(return_value=[]))
    await app.state.jobs.init()

    jev_responses = iter([
        {"answers": {"route": {"type": "choice", "choice": "zh", "confidence": 0.35}}},   # cold -> no thrash, loads zh
        {"answers": {"route": {"type": "choice", "choice": "code", "confidence": 0.44}}}, # zh loaded & 0.44 < 0.45 -> sticky:zh
        {"answers": {"route": {"type": "choice", "choice": "code", "confidence": 0.45}}}, # zh loaded & 0.45 >= 0.45 -> switch to code
    ])

    async def upstream(_req: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json=next(jev_responses))

    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    transport(upstream)
    async with client:
        # 1. Cold start: even low confidence routes directly to Jev's choice.
        r1 = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "聊聊天气"}],
        })
        assert r1.status_code == 200
        assert r1.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-zh"
        assert r1.headers["x-tarmac-route-reason"] == "jev:zh:0.35"

        # 2. zh is resident in memory; Jev suggests code at 0.44 (< 0.45) -> sticky holds zh!
        r2 = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "顺便看下这个配置"}],
        })
        assert r2.status_code == 200
        assert r2.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-zh"
        assert r2.headers["x-tarmac-route-reason"] == "sticky:zh"
        assert mock.lifecycle_log == [("start", "deepseek-v4.1-k158-zh")]

        # 3. Jev suggests code at 0.45 (>= 0.45) -> evicts zh and switches to code!
        r3 = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "重写这个异步调度器"}],
        })
        assert r3.status_code == 200
        assert r3.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k140-code"
        assert r3.headers["x-tarmac-route-reason"] == "jev:code:0.45"
        assert mock.lifecycle_log == [
            ("start", "deepseek-v4.1-k158-zh"),
            ("stop", "deepseek-v4.1-k158-zh"),
            ("start", "deepseek-v4.1-k140-code"),
        ]


@pytest.mark.parametrize("failure_kind", ["timeout", "connect_error", "http_500", "bad_json"])
async def test_auto_route_deterministic_fallback_on_jev_failure(
    config, tmp_path, guard, memory, transport, monkeypatch, failure_kind,
):
    cat = _auto_catalog(tmp_path)
    mock = MockAdapter("mock")
    reg = AdapterRegistry()
    reg.register(mock)
    app = create_app(config, cat, reg, lambda: memory, guard, start_worker=False)
    monkeypatch.setattr(app.state.scheduler, "external_services", AsyncMock(return_value=[]))
    await app.state.jobs.init()

    async def failing_upstream(_req: httpx.Request) -> httpx.Response:
        if failure_kind == "timeout":
            raise httpx.ReadTimeout("timed out")
        if failure_kind == "connect_error":
            raise httpx.ConnectError("connection refused")
        if failure_kind == "http_500":
            return httpx.Response(500, text="internal error")
        return httpx.Response(200, json={"unexpected": True})

    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    transport(failing_upstream)
    async with client:
        code_res = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "修复这段报错：\n```python\nTraceback: KeyError\n```"}],
        })
        assert code_res.status_code == 200
        assert code_res.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k140-code"
        assert code_res.headers["x-tarmac-route-reason"] == "fallback:code"

        zh_res = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "请用优美的散文风格描写江南春雨"}],
        })
        assert zh_res.status_code == 200
        assert zh_res.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-zh"
        assert zh_res.headers["x-tarmac-route-reason"] == "fallback:zh"


async def test_auto_route_streaming_and_non_streaming_preserve_last_generation_and_headers(
    config, tmp_path, guard, memory, transport, monkeypatch,
):
    cat = _auto_catalog(tmp_path, engine="mock_chat")
    reg = AdapterRegistry()
    reg.register(_SpeedChatAdapter(config.storage))
    app = create_app(config, cat, reg, lambda: memory, guard, start_worker=False)
    monkeypatch.setattr(app.state.scheduler, "external_services", AsyncMock(return_value=[]))
    clock = _FakeClock(10.0)
    app.state.scheduler.activity._clock = clock
    await app.state.jobs.init()

    sse_payload = (
        f"data: {json.dumps({'choices': [{'delta': {'content': 'def f(): pass'}}]})}\n\n"
        f"data: {json.dumps({'choices': [{'delta': {}, 'finish_reason': 'stop'}], 'timings': {'predicted_n': 32, 'predicted_per_second': 71.4}})}\n\n"
        "data: [DONE]\n\n"
    ).encode()

    async def upstream(req: httpx.Request) -> httpx.Response:
        if req.url.path == "/v1/systemone":
            body = json.loads(req.content)
            choice = "code" if "def" in body["state"]["user_request"] else "zh"
            return httpx.Response(200, json={
                "answers": {"route": {"type": "choice", "choice": choice, "confidence": 0.96}},
            })
        assert req.url.path == "/v1/chat/completions"
        req_json = json.loads(req.content)
        clock.advance(0.5)
        if req_json.get("stream"):
            assert req_json["model"] == "deepseek-v4.1-k140-code"
            return httpx.Response(200, headers={"Content-Type": "text/event-stream"}, content=sse_payload)
        assert req_json["model"] == "deepseek-v4.1-k158-zh"
        return httpx.Response(200, json={
            "id": "chatcmpl-zh-1",
            "object": "chat.completion",
            "model": "deepseek-v4.1-k158-zh",
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "江南春雨"}, "finish_reason": "stop"}],
            "usage": {"prompt_tokens": 12, "completion_tokens": 20},
            "timings": {"predicted_n": 20, "predicted_per_second": 37.5, "prompt_ms": 90.0},
        })

    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    transport(upstream)
    async with client:
        # 1. Streaming passthrough
        stream_res = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "写出 def solve()"}],
            "stream": True,
        })
        assert stream_res.status_code == 200
        assert stream_res.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k140-code"
        assert stream_res.headers["x-tarmac-route-reason"] == "jev:code:0.96"
        assert stream_res.content == sse_payload

        act_stream = (await client.get("/api/activity")).json()
        assert act_stream["last_generation"]["model_id"] == "deepseek-v4.1-k140-code"
        assert act_stream["last_generation"]["tok_per_sec"] == pytest.approx(71.4)
        assert act_stream["last_generation"]["output_tokens"] == 32

        # 2. Non-streaming passthrough
        json_res = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "润色这段中文段落"}],
            "stream": False,
        })
        assert json_res.status_code == 200
        assert json_res.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-zh"
        assert json_res.headers["x-tarmac-route-reason"] == "jev:zh:0.96"
        assert json_res.json()["choices"][0]["message"]["content"] == "江南春雨"

        act_json = (await client.get("/api/activity")).json()
        assert act_json["last_generation"]["model_id"] == "deepseek-v4.1-k158-zh"
        assert act_json["last_generation"]["tok_per_sec"] == pytest.approx(37.5)
        assert act_json["last_generation"]["output_tokens"] == 20


async def test_llama_cpp_server_bin_validation_and_arg_hygiene(storage, transport, spawned, tmp_path, monkeypatch):
    valid_bin = tmp_path / "llama-nonuniform" / "llama-server"
    valid_bin.parent.mkdir(parents=True)
    valid_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
    valid_bin.chmod(0o755)

    non_exec = tmp_path / "not-exec"
    non_exec.write_text("x", encoding="utf-8")
    non_exec.chmod(0o644)

    # Validation security checks
    assert validate_server_bin(str(valid_bin), "m1") == valid_bin
    for bad in (
        "",
        "   ",
        123,
        ["/bin/sh"],
        "-ngl",
        "relative/llama-server",
        f"{valid_bin} --evil",
        f"{valid_bin};id",
        f"{valid_bin}|cat",
        f"{valid_bin}\n--flag",
        str(tmp_path / "does-not-exist"),
        str(valid_bin.parent),  # directory, not regular file
        str(non_exec),          # not executable
    ):
        with pytest.raises(AdapterOperationError):
            validate_server_bin(bad, "m1")

    # Top-level server_bin lifts into engine_config and preserves property access
    model_dir = storage.models_root / "ds-code"
    model_dir.mkdir(parents=True)
    (model_dir / "main-00001-of-00005.gguf").touch()
    (model_dir / "draft-q2.gguf").touch()

    model = ModelSpec(
        id="deepseek-v4.1-k140-code",
        name="DS Code",
        modality=Modality.LLM,
        engine="llama_cpp",
        path=model_dir,
        est_ram_gb=50.5,
        tier=ResidencyTier.EXCLUSIVE,
        server_bin=str(valid_bin),
        engine_config={
            "model_file": "main-00001-of-00005.gguf",
            "draft_model_file": "draft-q2.gguf",
            "context_size": 8192,
            "gpu_layers": 99,
            "extra_args": ["-ngld", "99", "-fa", "on", "--fit", "off", "--spec-type", "draft-dspark", "--spec-draft-n-max", "15", "--jinja"],
        },
    )
    assert model.server_bin == str(valid_bin)
    assert "server_bin" not in model.model_dump(exclude={"engine_config"})

    monkeypatch.setattr("tarmac.adapters.llama_cpp.reserve_managed_port", lambda: nullcontext(19140))

    async def ready_ok(_req: httpx.Request) -> httpx.Response:
        return httpx.Response(200)

    transport(ready_ok)
    adapter = LlamaCppAdapter(storage)
    await adapter.start(model)
    try:
        argv = list(spawned[0][0])
        assert argv[0] == str(valid_bin)
        assert argv[argv.index("-md") + 1] == str(model_dir / "draft-q2.gguf")
        assert argv.count("--fit") == 1
        assert argv[argv.index("--fit") + 1] == "off"
        assert "--spec-type" in argv and argv[argv.index("--spec-type") + 1] == "draft-dspark"
        assert argv.count("--ctx-size") == 1 and argv.count("-c") == 0
        assert argv.count("--n-gpu-layers") == 1 and argv.count("-ngl") == 0
    finally:
        await adapter.stop(model)

    # Extra args with -c / -ngl avoid duplicate structured flags
    override_model = ModelSpec(
        id="ds-zh",
        name="DS ZH",
        modality=Modality.LLM,
        engine="llama_cpp",
        path=model_dir,
        est_ram_gb=50.5,
        tier=ResidencyTier.EXCLUSIVE,
        engine_config={
            "server_bin": str(valid_bin),
            "model_file": "main-00001-of-00005.gguf",
            "extra_args": ["-ngl", "99", "-c", "8192", "-fa", "on", "--fit", "off", "--jinja"],
        },
    )
    await adapter.start(override_model)
    try:
        argv2 = list(spawned[1][0])
        assert "--ctx-size" not in argv2 and "-c" in argv2
        assert "--n-gpu-layers" not in argv2 and "-ngl" in argv2
        assert "-md" not in argv2
    finally:
        await adapter.stop(override_model)

    # Conflicting duplicate --fit or dual draft model specification is rejected
    conflict_fit = override_model.model_copy(update={
        "engine_config": {**override_model.engine_config, "extra_args": ["--fit", "on", "--fit", "off"]},
    })
    with pytest.raises(AdapterOperationError, match="conflicting duplicate --fit"):
        await adapter.start(conflict_fit)

    conflict_draft = model.model_copy(update={
        "engine_config": {**model.engine_config, "extra_args": ["-md", str(model_dir / "draft-q2.gguf")]},
    })
    with pytest.raises(AdapterOperationError, match="draft_model_file"):
        await adapter.start(conflict_draft)

    reserved_override = override_model.model_copy(update={
        "engine_config": {**override_model.engine_config, "extra_args": ["--port", "9999"]},
    })
    with pytest.raises(AdapterOperationError, match="managed flag --port"):
        await adapter.start(reserved_override)


async def test_repo_catalog_capabilities_verify_config_v1_models_and_doctor(tmp_path):
    cfg = load_tarmac_config(REPO_TARMAC_YAML)
    catalog = load_model_catalog(REPO_MODELS_YAML)
    by_id = {m.id: m for m in catalog.models}

    assert cfg.memory.hard_budget_gb == pytest.approx(52.0)
    assert cfg.memory.system_reserve_gb == pytest.approx(12.0)
    assert cfg.memory.soft_budget_gb == pytest.approx(38.0)
    assert cfg.tool_loop_guard is True

    # deepseek-v4.1-auto is placed right after splash-qwen4-35b-a3b-q6k
    ids = [m.id for m in catalog.models]
    assert ids[0] == "splash-qwen4-35b-a3b-q6k"
    assert ids[1] == "deepseek-v4.1-auto"

    expected_reasoning = {
        "deepseek-v4.1-auto": True,
        "deepseek-v4.1-k158-agent": True,
        "deepseek-v4.1-k140-code": False,
        "deepseek-v4.1-k158-zh": False,
    }
    for mid, want_reasoning in expected_reasoning.items():
        assert mid in by_id
        assert client_model_capabilities(by_id[mid]) == {
            "input": ["text"],
            "contextWindow": 65536,
            "maxTokens": 4096,
            "reasoning": want_reasoning,
        }
        assert by_id[mid].est_ram_gb == pytest.approx(50.5)
        assert by_id[mid].tier == ResidencyTier.EXCLUSIVE

    auto_cfg = by_id["deepseek-v4.1-auto"].engine_config
    assert by_id["deepseek-v4.1-auto"].engine == "auto_route"
    assert auto_cfg["tools_target"] == "deepseek-v4.1-k158-agent"
    assert auto_cfg["default_target"] == "deepseek-v4.1-k158-zh"
    assert auto_cfg["switch_min_confidence"] == pytest.approx(0.12)

    for mid in ("deepseek-v4.1-k158-agent", "deepseek-v4.1-k140-code", "deepseek-v4.1-k158-zh"):
        spec = by_id[mid]
        assert spec.server_bin == "~/.local/lib/llama-cpp/llama-server"
        extra = spec.engine_config["extra_args"]
        assert "-ctk" in extra and extra[extra.index("-ctk") + 1] == "q8_0"
        assert "-ctv" in extra and extra[extra.index("-ctv") + 1] == "q8_0"
        assert "--dry-multiplier" in extra and extra[extra.index("--dry-multiplier") + 1] == "0.8"
        assert "--repeat-penalty" in extra and extra[extra.index("--repeat-penalty") + 1] == "1.08"
        assert "--fit" in extra and extra[extra.index("--fit") + 1] == "off"
        assert "--jinja" in extra
        req_defaults = spec.engine_config["request_defaults"]
        assert req_defaults["max_tokens"] == 4096
        assert req_defaults["repeat_penalty"] == pytest.approx(1.08)

    assert "draft_model_file" in by_id["deepseek-v4.1-k140-code"].engine_config
    assert "draft_model_file" not in by_id["deepseek-v4.1-k158-zh"].engine_config
    assert "draft_model_file" not in by_id["deepseek-v4.1-k158-agent"].engine_config
    assert by_id["deepseek-v4.1-k158-agent"].engine_config["request_defaults"]["chat_template_kwargs"] == {
        "enable_thinking": True,
    }
    assert by_id["deepseek-v4.1-k140-code"].engine_config["request_defaults"]["chat_template_kwargs"] == {
        "enable_thinking": False,
    }
    assert by_id["deepseek-v4.1-k158-zh"].engine_config["request_defaults"]["chat_template_kwargs"] == {
        "enable_thinking": False,
    }

    # Branding never leaks raw "auto_route" and renders clean display names for all 4 DeepSeek models
    pub = branding.published(catalog, cfg)
    assert "auto_route" not in pub["deepseek-v4.1-auto"]
    assert "Auto" in pub["deepseek-v4.1-auto"]
    assert pub["deepseek-v4.1-k158-agent"] == "DeepSeek V4.1 K158 Agent · IQ1_S · llama.cpp 〔Tarmac〕"
    narrow = branding.names(catalog, "plane_icon", "ultra_short")
    assert narrow["deepseek-v4.1-auto"] == "✈️ DS4.1·Auto"
    assert "DS4.1" in narrow["deepseek-v4.1-k158-agent"]

    # Pi sync + verify-config zero drift
    home = tmp_path / "home"
    connect.apply_pi_connection(home, catalog)
    sync_report = consistency.check_pi_models_consistency(home, catalog)
    assert sync_report.registered is True
    assert sync_report.consistent is True
    assert sync_report.drifts == []

    # /v1/models exposes deepseek-v4.1-auto & k158-agent with context_length=65536
    app = create_app(cfg, catalog, AdapterRegistry(), start_worker=False)
    await app.state.jobs.init()
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    ) as client:
        v1_models = {item["id"]: item for item in (await client.get("/v1/models")).json()["data"]}
        assert "deepseek-v4.1-auto" in v1_models
        assert "deepseek-v4.1-k158-agent" in v1_models
        assert v1_models["deepseek-v4.1-auto"]["context_length"] == 65536
        assert v1_models["deepseek-v4.1-k158-agent"]["context_length"] == 65536
        assert "auto_route" not in v1_models["deepseek-v4.1-auto"]["name"]

    # Doctor validates auto_route targets + tools_target without complaining
    report = await upgrades.run_doctor(cfg, catalog, home=home)
    auto_health = next(m for m in report.models if m.model_id == "deepseek-v4.1-auto")
    assert auto_health.path_exists is True
    assert auto_health.notes == []

    # Broken auto_route target is flagged by doctor
    broken_auto = by_id["deepseek-v4.1-auto"].model_copy(update={
        "engine_config": {
            **by_id["deepseek-v4.1-auto"].engine_config,
            "targets": {"code": "nonexistent-target"},
        },
    })
    broken_report = await upgrades.run_doctor(cfg, ModelCatalog(models=[broken_auto]), home=home)
    assert broken_report.models[0].path_exists is False
    assert any("nonexistent-target" in note for note in broken_report.models[0].notes)
    assert any("tools_target" in note for note in broken_report.models[0].notes)


async def test_50g_exclusive_pure_runway_budget_evicts_and_preserves_warm_guardrails(
    config, tmp_path, guard, memory, monkeypatch,
):
    warm_a = ModelSpec(
        id="warm-a", name="Warm A", modality=Modality.LLM, engine="mock",
        path=tmp_path / "warm-a", est_ram_gb=20.0, tier=ResidencyTier.WARM, requires_external_ssd=False,
    )
    warm_over = ModelSpec(
        id="warm-too-big", name="Warm Big", modality=Modality.LLM, engine="mock",
        path=tmp_path / "warm-big", est_ram_gb=40.0, tier=ResidencyTier.WARM, requires_external_ssd=False,
    )
    micro_asr = ModelSpec(
        id="whisper-micro", name="Whisper", modality=Modality.ASR, engine="mock",
        path=tmp_path / "whisper", est_ram_gb=2.5, tier=ResidencyTier.MICRO, requires_external_ssd=False,
    )
    ds_code = ModelSpec(
        id="deepseek-v4.1-k140-code", name="DS Code", modality=Modality.LLM, engine="mock",
        path=tmp_path / "ds-code", est_ram_gb=50.5, tier=ResidencyTier.EXCLUSIVE, requires_external_ssd=False,
    )
    ds_zh = ModelSpec(
        id="deepseek-v4.1-k158-zh", name="DS ZH", modality=Modality.LLM, engine="mock",
        path=tmp_path / "ds-zh", est_ram_gb=50.5, tier=ResidencyTier.EXCLUSIVE, requires_external_ssd=False,
    )
    cat = ModelCatalog(models=[warm_a, warm_over, micro_asr, ds_code, ds_zh])
    mock = MockAdapter("mock")
    reg = AdapterRegistry()
    reg.register(mock)

    # Repo default config now allows 52.0 GiB hard budget while keeping 38.0 GiB soft budget.
    assert config.memory.hard_budget_gb == pytest.approx(52.0)
    assert config.memory.soft_budget_gb == pytest.approx(38.0)

    scheduler = MemoryLeaseScheduler(config.memory, cat, reg, guard, lambda: memory)
    # Even with Laya-MLX cooperative service hot (0.95 GiB), 50.5 + 0.95 = 51.45 <= 52.0 fits!
    laya_svc = ExternalServiceStatus(
        name="Laya-MLX", port=18088, listening=True, residency="loaded",
        footprint_gb=0.95, category="cooperative",
    )
    monkeypatch.setattr(scheduler, "external_services", AsyncMock(return_value=[laya_svc]))

    async with scheduler.lease("warm-a"), scheduler.lease("whisper-micro"):
        pass
    assert scheduler.loaded_model_ids() == {"warm-a", "whisper-micro"}

    # Requesting 50.5G exclusive clears both warm-a and non-pinned micro_asr before loading!
    async with scheduler.lease("deepseek-v4.1-k140-code"):
        assert scheduler.loaded_model_ids() == {"deepseek-v4.1-k140-code"}

    # Switching to the other 50.5G exclusive cartridge cleanly evicts the first one.
    async with scheduler.lease("deepseek-v4.1-k158-zh"):
        assert scheduler.loaded_model_ids() == {"deepseek-v4.1-k158-zh"}

    # Normal warm slot red line (38.0 GiB soft budget) is still enforced!
    with pytest.raises(MemoryBudgetError, match="38 GiB"):
        async with scheduler.lease("warm-too-big"):
            pass

    # Under legacy 44.0 GiB hard budget, 50.5G model is cleanly blocked; raising budget unblocks it.
    scheduler.config.hard_budget_gb = 44.0
    await scheduler.evict_all(include_micro=True)
    with pytest.raises(MemoryBudgetError, match="44 GiB hard budget"):
        async with scheduler.lease("deepseek-v4.1-k140-code"):
            pass

    scheduler.config.hard_budget_gb = 52.0
    async with scheduler.lease("deepseek-v4.1-k140-code"):
        assert scheduler.loaded_model_ids() == {"deepseek-v4.1-k140-code"}


async def test_policy_upgrade_to_52g_adjusts_reserve_and_rejects_over_total(
    config, tmp_path, guard, memory, monkeypatch,
):
    cfg_dir = tmp_path / "cfg"
    cfg_dir.mkdir()
    monkeypatch.setenv("TARMAC_CONFIG_DIR", str(cfg_dir))
    config.memory.hard_budget_gb = 44.0
    config.memory.system_reserve_gb = 20.0

    cat = ModelCatalog(models=[])
    app = create_app(config, cat, AdapterRegistry(), lambda: memory, guard, start_worker=False)
    await app.state.jobs.init()

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    ) as client:
        ok = await client.post("/api/onboard/policy", json={"hard_budget_gb": 52.0})
        assert ok.status_code == 200
        assert ok.json()["memory"]["hard_budget_gb"] == pytest.approx(52.0)
        assert ok.json()["memory"]["system_reserve_gb"] == pytest.approx(12.0)

        too_high = await client.post("/api/onboard/policy", json={"hard_budget_gb": 65.0})
        assert too_high.status_code == 422


async def test_llama_cpp_without_server_bin_keeps_default_current_path(storage, transport, spawned, tmp_path, monkeypatch):
    fake_home = tmp_path / "home"
    current_bin = fake_home / ".local/lib/llama-current/llama-server"
    current_bin.parent.mkdir(parents=True)
    current_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
    current_bin.chmod(0o755)
    monkeypatch.setenv("HOME", str(fake_home))

    model_dir = storage.models_root / "legacy"
    model_dir.mkdir(parents=True)
    (model_dir / "legacy.gguf").touch()
    model = ModelSpec(
        id="legacy-gguf", name="Legacy", modality=Modality.LLM, engine="llama_cpp",
        path=model_dir, est_ram_gb=8.0, tier=ResidencyTier.WARM,
        engine_config={"model_file": "legacy.gguf", "context_size": 4096},
    )

    monkeypatch.setattr("tarmac.adapters.llama_cpp.reserve_managed_port", lambda: nullcontext(19141))

    async def ready_ok(_req: httpx.Request) -> httpx.Response:
        return httpx.Response(200)

    transport(ready_ok)
    adapter = LlamaCppAdapter(storage)
    await adapter.start(model)
    try:
        assert spawned[0][0][0] == str(current_bin)
    finally:
        await adapter.stop(model)


async def test_auto_route_resamples_loaded_slots_after_jev_call_to_prevent_reverse_eviction(
    config, tmp_path, guard, memory, transport, monkeypatch,
):
    cat = _auto_catalog(tmp_path)
    mock = MockAdapter("mock")
    reg = AdapterRegistry()
    reg.register(mock)
    app = create_app(config, cat, reg, lambda: memory, guard, start_worker=False)
    scheduler = app.state.scheduler
    monkeypatch.setattr(scheduler, "external_services", AsyncMock(return_value=[]))
    await app.state.jobs.init()

    # Initially zh is resident in memory.
    async with scheduler.lease("deepseek-v4.1-k158-zh"):
        pass
    assert scheduler.loaded_model_ids() == {"deepseek-v4.1-k158-zh"}

    async def upstream(_req: httpx.Request) -> httpx.Response:
        # While the classifier call is in flight, another request swaps the resident slot to code.
        async with scheduler.lease("deepseek-v4.1-k140-code"):
            pass
        assert scheduler.loaded_model_ids() == {"deepseek-v4.1-k140-code"}
        return httpx.Response(200, json={
            "answers": {"route": {"type": "choice", "choice": "code", "confidence": 0.30}},
        })

    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    transport(upstream)
    async with client:
        res = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "quick check"}],
        })
        assert res.status_code == 200
        assert res.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k140-code"
        assert res.headers["x-tarmac-route-reason"] == "jev:code:0.30"
        assert scheduler.loaded_model_ids() == {"deepseek-v4.1-k140-code"}


async def test_llama_cpp_path_traversal_symlink_and_flag_alias_hardening(
    storage, transport, spawned, tmp_path, monkeypatch,
):
    real_bin = tmp_path / "bin" / "llama-server"
    real_bin.parent.mkdir(parents=True)
    real_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
    real_bin.chmod(0o755)

    # Reject ".." traversal in server_bin
    traversal_bin = f"{real_bin.parent}/../bin/llama-server"
    with pytest.raises(AdapterOperationError):
        validate_server_bin(traversal_bin, "m1")

    # Reject dangling symlink and symlink loop
    dangling = tmp_path / "dangling-server"
    dangling.symlink_to(tmp_path / "nonexistent-target")
    with pytest.raises(AdapterOperationError):
        validate_server_bin(str(dangling), "m1")

    loop_a = tmp_path / "loop-a"
    loop_b = tmp_path / "loop-b"
    loop_a.symlink_to(loop_b)
    loop_b.symlink_to(loop_a)
    with pytest.raises(AdapterOperationError):
        validate_server_bin(str(loop_a), "m1")

    # Valid symlink to regular executable resolves to canonical real path
    good_link = tmp_path / "good-link-server"
    good_link.symlink_to(real_bin)
    assert validate_server_bin(str(good_link), "m1") == real_bin.resolve()

    # _gguf must block "../" escape and absolute-path override outside model root
    outside = storage.models_root / "outside.gguf"
    outside.touch()
    model_dir = storage.models_root / "boxed"
    model_dir.mkdir(parents=True)
    (model_dir / "ok.gguf").touch()
    (model_dir / "draft.gguf").touch()

    adapter = LlamaCppAdapter(storage)
    monkeypatch.setattr("tarmac.adapters.llama_cpp.reserve_managed_port", lambda: nullcontext(19142))

    async def ready_ok(_req: httpx.Request) -> httpx.Response:
        return httpx.Response(200)

    transport(ready_ok)

    for bad_cfg in (
        {"server_bin": str(real_bin), "model_file": "../outside.gguf"},
        {"server_bin": str(real_bin), "model_file": str(outside)},
        {"server_bin": str(real_bin), "model_file": "ok.gguf", "draft_model_file": "../outside.gguf"},
        {"server_bin": str(real_bin), "model_file": "ok.gguf", "draft_model_file": str(outside)},
    ):
        escaped = ModelSpec(
            id="escaped-gguf", name="Escaped", modality=Modality.LLM, engine="llama_cpp",
            path=model_dir, est_ram_gb=8.0, tier=ResidencyTier.WARM, engine_config=bad_cfg,
        )
        with pytest.raises(AdapterOperationError):
            await adapter.start(escaped)

    # Alias conflicts: -fit vs --fit, draft_model_file vs --spec-draft-model, -md vs --spec-draft-model
    for bad_cfg in (
        {"server_bin": str(real_bin), "model_file": "ok.gguf", "extra_args": ["-fit", "on", "--fit", "off"]},
        {"server_bin": str(real_bin), "model_file": "ok.gguf", "draft_model_file": "draft.gguf", "extra_args": ["--spec-draft-model", "draft.gguf"]},
        {"server_bin": str(real_bin), "model_file": "ok.gguf", "extra_args": ["-md", "draft.gguf", "--spec-draft-model", "draft.gguf"]},
    ):
        conflicting = ModelSpec(
            id="alias-conflict", name="Conflict", modality=Modality.LLM, engine="llama_cpp",
            path=model_dir, est_ram_gb=8.0, tier=ResidencyTier.WARM, engine_config=bad_cfg,
        )
        with pytest.raises(AdapterOperationError):
            await adapter.start(conflicting)


async def test_auto_route_fallback_neutral_sticky_default_and_route_key_charset(
    config, tmp_path, guard, memory, transport, monkeypatch,
):
    cat = _auto_catalog(tmp_path)
    mock = MockAdapter("mock")
    reg = AdapterRegistry()
    reg.register(mock)
    app = create_app(config, cat, reg, lambda: memory, guard, start_worker=False)
    scheduler = app.state.scheduler
    monkeypatch.setattr(scheduler, "external_services", AsyncMock(return_value=[]))
    await app.state.jobs.init()

    async def down(_req: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("offline")

    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    transport(down)
    async with client:
        # 1. Cold + neutral English text -> default_target (code) is reachable!
        r_cold = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "hello there"}],
        })
        assert r_cold.status_code == 200
        assert r_cold.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k140-code"
        assert r_cold.headers["x-tarmac-route-reason"] == "fallback:code"

        # 2. Hot code + neutral English short sentence -> sticks to code without evicting!
        r_sticky_code = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "thanks, continue"}],
        })
        assert r_sticky_code.status_code == 200
        assert r_sticky_code.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k140-code"
        assert r_sticky_code.headers["x-tarmac-route-reason"] == "sticky:code"

        # 3. Explicit Chinese prompt -> routes to zh
        r_zh = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "请总结一下这段历史"}],
        })
        assert r_zh.status_code == 200
        assert r_zh.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-zh"
        assert r_zh.headers["x-tarmac-route-reason"] == "fallback:zh"

        # 4. Hot zh + neutral English short sentence -> sticks to zh without evicting!
        r_sticky_zh = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "go on"}],
        })
        assert r_sticky_zh.status_code == 200
        assert r_sticky_zh.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-zh"
        assert r_sticky_zh.headers["x-tarmac-route-reason"] == "sticky:zh"


async def test_auto_route_rejects_unsafe_route_key_charset(config, tmp_path, guard, memory):
    cat = _auto_catalog(tmp_path)
    reg = AdapterRegistry()
    reg.register(MockAdapter("mock"))

    # Non-ASCII or CRLF route keys must be rejected cleanly (HTTP 502 AdapterOperationError, not 500)
    for bad_key in ("中文", "code\r\nX-Inject: 1", "bad key"):
        bad_auto = cat.models[0].model_copy(update={
            "engine_config": {
                **cat.models[0].engine_config,
                "targets": {bad_key: "deepseek-v4.1-k140-code"},
            },
        })
        bad_cat = ModelCatalog(models=[bad_auto, *cat.models[1:]])
        bad_app = create_app(config, bad_cat, reg, lambda: memory, guard, start_worker=False)
        await bad_app.state.jobs.init()
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=bad_app), base_url="http://127.0.0.1:19000", trust_env=False,
        ) as bad_client:
            resp = await bad_client.post("/v1/chat/completions", json={
                "model": "deepseek-v4.1-auto",
                "messages": [{"role": "user", "content": "hi"}],
            })
            assert resp.status_code == 502


async def test_systemone_allows_lan_private_hosts_and_rejects_public_hosts(
    config, tmp_path, guard, memory, transport, monkeypatch,
):
    from tarmac.gateway import systemone

    assert systemone._service_base_url("http://127.0.0.1:18088") == "http://127.0.0.1:18088"
    assert systemone._service_base_url("http://10.0.3.9:18088/") == "http://10.0.3.9:18088"
    assert systemone._service_base_url("http://10.0.0.5:18088") == "http://10.0.0.5:18088"
    assert systemone._service_base_url("http://172.16.8.4:18088") == "http://172.16.8.4:18088"
    assert systemone._service_base_url("http://169.254.10.2:18088") == "http://169.254.10.2:18088"
    assert systemone._service_base_url("http://mac-mini.local:18088") == "http://mac-mini.local:18088"
    # Public IP/domain and non-http scheme fall back to safe loopback default
    assert systemone._service_base_url("http://8.8.8.8:18088") == systemone.DEFAULT_BASE_URL
    assert systemone._service_base_url("http://evil.example.com:18088") == systemone.DEFAULT_BASE_URL
    assert systemone._service_base_url("https://10.0.3.9:18088") == systemone.DEFAULT_BASE_URL

    cat = _auto_catalog(tmp_path, classifier_url="http://10.0.3.9:18088")
    app = create_app(config, cat, AdapterRegistry(), lambda: memory, guard, start_worker=False)
    await app.state.jobs.init()

    called_urls: list[str] = []

    async def upstream(req: httpx.Request) -> httpx.Response:
        called_urls.append(str(req.url))
        return httpx.Response(200, json={"answers": {"route": {"type": "choice", "choice": "code", "confidence": 0.9}}})

    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    transport(upstream)
    async with client:
        res = await client.post("/v1/systemone", json={"state": {"user_request": "hi"}, "questions": {"route": {"type": "choice"}}})
        assert res.status_code == 200
        assert called_urls == ["http://10.0.3.9:18088/v1/systemone"]


async def test_auto_route_virtual_model_rejected_with_400_on_non_chat_endpoints_without_cancelling_background(
    config, tmp_path, guard, memory, monkeypatch,
):
    cat = _auto_catalog(tmp_path)
    mock = MockAdapter("mock")
    reg = AdapterRegistry()
    reg.register(mock)
    app = create_app(config, cat, reg, lambda: memory, guard, start_worker=False)
    scheduler = app.state.scheduler
    monkeypatch.setattr(scheduler, "external_services", AsyncMock(return_value=[]))
    await app.state.jobs.init()

    epoch_before = scheduler.foreground_epoch
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    ) as client:
        r_load = await client.post("/api/models/deepseek-v4.1-auto/load")
        assert r_load.status_code == 400
        assert "/v1/chat/completions" in r_load.json()["detail"]

        r_invoke = await client.post("/api/invoke", json={"model_id": "deepseek-v4.1-auto", "payload": {}})
        assert r_invoke.status_code == 400
        assert "/v1/chat/completions" in r_invoke.json()["detail"]

        r_bg = await client.post("/api/background-text", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "hi"}],
        })
        assert r_bg.status_code == 400
        assert "/v1/chat/completions" in r_bg.json()["detail"]

        r_prefill = await client.post("/api/prefill", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "hi"}],
        })
        assert r_prefill.status_code == 400
        assert "/v1/chat/completions" in r_prefill.json()["detail"]

    # None of those rejected requests entered scheduler.foreground()!
    assert scheduler.foreground_epoch == epoch_before


async def test_auto_route_tools_target_0ms_bypass_and_tool_choice_none_uses_jev(
    config, tmp_path, guard, memory, transport, monkeypatch,
):
    cat = _auto_catalog(tmp_path, tools_target="deepseek-v4.1-k158-agent")
    mock = MockAdapter("mock")
    reg = AdapterRegistry()
    reg.register(mock)
    app = create_app(config, cat, reg, lambda: memory, guard, start_worker=False)
    monkeypatch.setattr(app.state.scheduler, "external_services", AsyncMock(return_value=[]))
    await app.state.jobs.init()

    jev_calls = 0

    async def upstream(_req: httpx.Request) -> httpx.Response:
        nonlocal jev_calls
        jev_calls += 1
        return httpx.Response(200, json={
            "answers": {"route": {"type": "choice", "choice": "zh", "confidence": 0.92}},
        })

    tools = [{"type": "function", "function": {"name": "read_file", "parameters": {"type": "object"}}}]
    client = httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    )
    transport(upstream)
    async with client:
        # 1. Non-empty tools (default tool_choice) -> 0ms direct route to tools_target, zero Jev calls
        r_agent = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "请帮我润色这段中文"}],
            "tools": tools,
        })
        assert r_agent.status_code == 200
        assert r_agent.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-agent"
        assert r_agent.headers["x-tarmac-route-reason"] == "tools:agent"
        assert "deepseek-v4.1-k158-agent" in r_agent.json()["choices"][0]["message"]["content"]
        assert jev_calls == 0

        # 2. Explicit tool_choice="auto" also hits tools_target directly
        r_auto = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "查看目录"}],
            "tools": tools,
            "tool_choice": "auto",
        })
        assert r_auto.status_code == 200
        assert r_auto.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-agent"
        assert r_auto.headers["x-tarmac-route-reason"] == "tools:agent"
        assert jev_calls == 0

        # 3. tool_choice="none" bypasses tools_target and falls back to normal Jev classification
        r_none = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "写一首关于春天的诗"}],
            "tools": tools,
            "tool_choice": "none",
        })
        assert r_none.status_code == 200
        assert r_none.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-zh"
        assert r_none.headers["x-tarmac-route-reason"] == "jev:zh:0.92"
        assert jev_calls == 1

        # 4. Empty tools=[] also goes through normal Jev classification
        r_empty = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "继续写第二段"}],
            "tools": [],
        })
        assert r_empty.status_code == 200
        assert r_empty.headers["x-tarmac-routed-model"] == "deepseek-v4.1-k158-zh"
        assert r_empty.headers["x-tarmac-route-reason"] == "jev:zh:0.92"
        assert jev_calls == 2


@pytest.mark.parametrize(
    ("bad_tools_target", "expected_note"),
    [
        ("nonexistent-agent", "unavailable"),
        ("deepseek-v4.1-auto", "another auto_route"),
        ("nested-auto", "another auto_route"),
        ("laya-mlx-systemone", "chat model"),
        ("", "invalid"),
        ("agent\r\nX-Inject: 1", "invalid"),
        (123, "invalid"),
    ],
)
async def test_auto_route_tools_target_invalid_config_rejected_by_doctor_and_gateway(
    config, tmp_path, guard, memory, bad_tools_target, expected_note,
):
    base_cat = _auto_catalog(tmp_path)
    nested_auto = base_cat.models[0].model_copy(update={"id": "nested-auto"})
    bad_auto = base_cat.models[0].model_copy(update={
        "engine_config": {
            **base_cat.models[0].engine_config,
            "tools_target": bad_tools_target,
        },
    })
    bad_cat = ModelCatalog(models=[bad_auto, nested_auto, *base_cat.models[1:]])

    # Doctor flags invalid tools_target
    report = await upgrades.run_doctor(config, bad_cat, home=tmp_path / "home")
    auto_health = next(m for m in report.models if m.model_id == "deepseek-v4.1-auto")
    assert auto_health.path_exists is False
    assert any(expected_note in note for note in auto_health.notes)

    # Gateway rejects invalid tools_target cleanly with HTTP 502
    reg = AdapterRegistry()
    reg.register(MockAdapter("mock"))
    app = create_app(config, bad_cat, reg, lambda: memory, guard, start_worker=False)
    await app.state.jobs.init()
    tools = [{"type": "function", "function": {"name": "read", "parameters": {"type": "object"}}}]
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    ) as client:
        resp = await client.post("/v1/chat/completions", json={
            "model": "deepseek-v4.1-auto",
            "messages": [{"role": "user", "content": "read file"}],
            "tools": tools,
        })
        assert resp.status_code == 502
