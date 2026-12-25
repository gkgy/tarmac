import asyncio
import base64
import json
import struct
import wave
from pathlib import Path

import httpx
import pytest

from tarmac.adapters.audio_asr import FasterWhisperAdapter
from tarmac.adapters.audio_tts import Qwen3TtsAdapter
from tarmac.adapters.h3capp import H3cAppAdapter
from tarmac.adapters.h3metal import H3MetalAdapter
from tarmac.adapters.llama_cpp import LlamaCppAdapter
from tarmac.adapters.omlx import OmlxAdapter
from tarmac.adapters.registry import build_default_adapters
from tarmac.core.scheduler import AdapterBusyError, AdapterOperationError
from tarmac.core.volume import VolumeUnavailableError
from tarmac.models import InvokeRequest, Modality, ModelSpec


def spec(storage, adapter, modality, **cfg):
    path = storage.models_root / "weights"
    path.mkdir(exist_ok=True)
    return ModelSpec(id="test-model", name="Test", path=path, engine=adapter.name, modality=modality,
                     tier="warm", est_ram_gb=2, engine_config=cfg)


def request(model, **payload):
    return InvokeRequest(model_id=model.id, payload=payload)


def test_registry_preserves_sprint_1_and_2_engines(storage):
    registry = build_default_adapters(storage)
    assert {registry.get(cls.name).__class__ for cls in (
        LlamaCppAdapter, OmlxAdapter, H3MetalAdapter, FasterWhisperAdapter, Qwen3TtsAdapter, H3cAppAdapter,
    )} == {LlamaCppAdapter, OmlxAdapter, H3MetalAdapter, FasterWhisperAdapter, Qwen3TtsAdapter, H3cAppAdapter}


async def test_llama_command_chat_and_managed_cleanup(storage, transport, spawned, monkeypatch):
    async def handler(req):
        if req.url.path == "/health":
            return httpx.Response(200)
        assert req.url.path == "/v1/chat/completions"
        assert json.loads(req.content)["model"] == "test-model"
        return httpx.Response(200, json={"choices": [{"message": {"content": "OK"}}]})

    adapter = LlamaCppAdapter(storage)
    model = spec(storage, adapter, Modality.VLM, model_file="model.gguf", mmproj_file="mmproj.gguf")
    from contextlib import nullcontext
    monkeypatch.setattr("tarmac.adapters.llama_cpp.reserve_managed_port", lambda: nullcontext(19123))
    for key in ("model_file", "mmproj_file"):
        (model.path / model.engine_config[key]).touch()
    transport(handler)
    await adapter.start(model)
    try:
        args, env, process = spawned[0]
        assert args[1:5] == ("--host", "127.0.0.1", "--port", "19123")
        assert args[args.index("--model") + 1] == str(model.path / "model.gguf")
        assert args[args.index("--mmproj") + 1] == str(model.path / "mmproj.gguf")
        assert env["TARMAC_OUTPUTS_ROOT"] == str(storage.outputs_root)
        assert await adapter.health(model)
        result = await adapter.invoke(model, request(model, messages=[{"role": "user", "content": "OK?"}]))
        assert result.data["choices"][0]["message"]["content"] == "OK"
    finally:
        await adapter.stop(model)
    assert process.returncode is not None
    assert not await adapter.health(model)


async def test_llama_failed_readiness_cleans_up(storage, transport, spawned):
    async def unready(req):
        return httpx.Response(503)

    transport(unready)
    adapter = LlamaCppAdapter(storage)
    model = spec(storage, adapter, Modality.LLM, startup_timeout=0.05)
    with pytest.raises(AdapterOperationError, match="existing GGUF"):
        await adapter.start(model)
    (model.path / "text.gguf").touch()
    with pytest.raises(AdapterOperationError, match="readiness probe timed out"):
        await adapter.start(model)
    assert spawned[0][2].returncode is not None
    assert not await adapter.health(model)


async def test_omlx_managed_uses_isolated_state_and_unload(storage, transport, spawned):
    async def handler(req):
        return httpx.Response(200, json={})

    calls = transport(handler)
    adapter = OmlxAdapter(storage)
    model = spec(storage, adapter, Modality.LLM, context_size=32768)
    await adapter.start(model)
    try:
        args, _, process = spawned[0]
        assert args[1] == "serve"
        assert args[args.index("--model-dir") + 1] == str(storage.models_root)
        state = Path(args[args.index("--base-path") + 1])
        assert state.is_relative_to(storage.outputs_root / "omlx-state")
        limits = json.loads((state / "model_settings.json").read_text())
        assert limits["models"]["weights"]["max_context_window"] == 32768
        assert "--api-key" not in args
    finally:
        await adapter.stop(model)
    assert calls[-1].method == "POST" and calls[-1].url.path == "/v1/models/weights/unload"
    assert process.returncode is not None


async def test_omlx_attach_key_is_header_only(storage, transport, spawned, tmp_path):
    token = "test-omlx-private-key"
    settings = tmp_path / "omlx-settings.json"
    settings.write_text(json.dumps({"auth": {"api_key": token}}))

    async def handler(req):
        assert req.headers["Authorization"] == f"Bearer {token}"
        assert token not in str(req.url) and token.encode() not in req.content
        if req.url.path == "/v1/chat/completions":
            assert json.loads(req.content)["model"] == "local-alias"
            return httpx.Response(200, json={"choices": []})
        return httpx.Response(200)

    calls = transport(handler)
    adapter = OmlxAdapter(storage)
    model = spec(storage, adapter, Modality.LLM, base_url="http://127.0.0.1:18765",
                 alias="local-alias", settings_file=str(settings))
    await adapter.start(model)
    result = await adapter.invoke(model, request(model, messages=[]))
    assert result.data == {"choices": []}
    await adapter.stop(model)
    assert [req.url.path for req in calls] == ["/health", "/v1/chat/completions", "/v1/models/local-alias/unload"]
    assert not spawned


async def test_h3metal_arguments_png_and_guard(storage, monkeypatch):
    adapter = H3MetalAdapter(storage)
    model = spec(storage, adapter, Modality.IMAGE, executable="/test/h3metal")
    commands = []
    png = bytes.fromhex("89504e470d0a1a0a0000000d49484452") + struct.pack(">II", 1024, 1024)

    async def run(model_arg, args, *, on_output):
        assert model_arg == model
        commands.append(args)
        Path(args[args.index("-o") + 1]).write_bytes(png)
        if on_output:
            await on_output(b"denoising 3/6")

    progress = []

    async def report(fraction, phase):
        progress.append((fraction, phase))

    monkeypatch.setattr(adapter, "run_command", run)
    await adapter.start(model)
    result = await adapter.invoke(model, request(
        model, prompt="tea", size="1024x1024", seed=42, steps=6, min_area=1024,
        image="/ref.png", response_format="b64_json",
    ), progress=report)
    args = commands[0]
    assert args[:6] == ["/test/h3metal", "generate", "-p", "tea", "-s", "1024x1024"]
    assert args[8:] == ["--model", str(model.path), "--seed", "42", "--steps", "6",
                       "--min-area", "1024", "-i", "/ref.png"]
    assert result.data["size"] == "1024x1024"
    assert base64.b64decode(result.data["data"][0]["b64_json"]) == png
    assert progress == [(0.0, "loading image model"), (0.5, "denoising 3/6")]
    await adapter.stop(model)
    monkeypatch.setattr("tarmac.core.volume.os.path.ismount", lambda _: False)
    with pytest.raises(VolumeUnavailableError):
        await adapter.start(model)


async def test_h3metal_multi_image_without_seed(storage, monkeypatch):
    adapter = H3MetalAdapter(storage)
    model = spec(storage, adapter, Modality.IMAGE, executable="/test/h3metal")
    png = bytes.fromhex("89504e470d0a1a0a0000000d49484452") + struct.pack(">II", 1024, 1024)
    paths = []

    async def run(model_arg, args, *, on_output):
        assert "--seed" in args, "multi-image generation requires an explicit --seed"
        seed = int(args[args.index("--seed") + 1])
        count = int(args[args.index("-n") + 1])
        destination = Path(args[args.index("-o") + 1])
        for index in range(count):
            path = destination.with_stem(f"{destination.stem}_{seed + index}")
            path.write_bytes(png)
            paths.append(str(path))

    monkeypatch.setattr(adapter, "run_command", run)
    await adapter.start(model)
    result = await adapter.invoke(model, request(model, prompt="tea", n=2))
    assert len(paths) == 2
    assert result.data["data"] == [{"path": path} for path in paths]


async def test_subprocess_cancel_reaps_only_owned_process(storage, spawned):
    adapter = H3MetalAdapter(storage)
    model = spec(storage, adapter, Modality.IMAGE)
    await adapter.start(model)
    task = asyncio.create_task(adapter.run_command(model, ["/test/h3metal"]))
    async with asyncio.timeout(2):
        while model.id not in adapter._active:
            await asyncio.sleep(0.005)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    assert spawned[0][2].returncode is not None
    assert not adapter._active
    await adapter.stop(model)


async def test_asr_local_path_bytes_and_cleanup(storage, monkeypatch):
    adapter = FasterWhisperAdapter(storage)
    model = spec(storage, adapter, Modality.ASR, python_executable="/local/whisper/python")
    paths = []

    async def run(model_arg, args, stdin):
        assert model_arg == model and args[0] == "/local/whisper/python"
        assert args[2:4] == ["asr", str(model.path)]
        source = Path(json.loads(stdin)["path"])
        assert source.read_bytes() == b"test audio"
        paths.append(source)
        Path(args[4]).write_text(json.dumps({"text": "测试", "language": "zh", "segments": []}))

    monkeypatch.setattr(adapter, "run_command", run)
    await adapter.start(model)
    source = model.path / "source.wav"
    source.write_bytes(b"test audio")
    for payload in ({"path": str(source)}, {"audio": b"test audio", "filename": "../../unsafe.wav"}):
        result = await adapter.invoke(model, request(model, **payload))
        assert result.data["text"] == "测试"
    assert paths[0] == source and source.exists()
    assert paths[1].is_relative_to(storage.outputs_root / "tmp") and not paths[1].exists()

    async def fail(*args, **kwargs):
        raise AdapterOperationError("ASR engine failed")

    monkeypatch.setattr(adapter, "run_command", fail)
    with pytest.raises(AdapterOperationError, match="ASR engine failed"):
        await adapter.invoke(model, request(model, audio=b"test audio"))
    assert list((storage.outputs_root / "tmp").iterdir()) == []
    await adapter.stop(model)


async def test_tts_worker_arguments_and_invalid_output_cleanup(storage, monkeypatch):
    adapter = Qwen3TtsAdapter(storage)
    model = spec(storage, adapter, Modality.TTS, python_executable="/local/voice/python")
    outputs = []

    async def run(model_arg, args, stdin):
        assert model_arg == model and args[0] == "/local/voice/python"
        assert args[2:4] == ["tts", str(model.path)]
        assert json.loads(stdin) == {"text": "本地", "instruct": "普通话", "language": "Chinese",
                                    "max_tokens": 160, "temperature": 0.75, "seed": 42}
        outputs.append(Path(args[4]))
        with wave.open(args[4], "wb") as stream:
            stream.setparams((1, 2, 24000, 0, "NONE", "not compressed"))
            stream.writeframes(b"\x01\x00" * 20)

    monkeypatch.setattr(adapter, "run_command", run)
    await adapter.start(model)
    result = await adapter.invoke(model, request(
        model, input="本地", instruct="普通话", language="Chinese", max_tokens=160, seed=42,
    ))
    assert outputs[0].parent == storage.outputs_root / "audio"
    assert result.data["audio"] == outputs[0].read_bytes()
    assert result.data["media_type"] == "audio/wav"

    async def invalid(model_arg, args, stdin):
        outputs.append(Path(args[4]))
        outputs[-1].write_bytes(b"invalid")

    monkeypatch.setattr(adapter, "run_command", invalid)
    with pytest.raises(AdapterOperationError, match="invalid WAV"):
        await adapter.invoke(model, request(model, input="test"))
    assert not outputs[-1].exists()
    await adapter.stop(model)


@pytest.fixture
def h3capp(storage, tmp_path):
    token = tmp_path / "token"
    token.write_text("example-local-video-token")
    adapter = H3cAppAdapter(storage, token_file=token)
    adapter.poll_interval = 0
    model = spec(storage, adapter, Modality.VIDEO)
    return adapter, model


async def test_h3capp_poll_download_and_token_rotation(h3capp, transport, spawned):
    adapter, model = h3capp
    old_token = adapter.token_file.read_text()
    new_token = "another-local-video-token"
    states = iter([
        {"engine_state": "ready"}, {"engine_state": "ready"},
        {"is_generating": True, "progress_fraction": 0.25, "phase": "denoising"},
        {"is_generating": False, "result_available": True},
    ])
    mp4 = b"\x00\x00\x00\x18ftypmp42video"

    async def handler(req):
        assert req.headers["Authorization"] == f"Bearer {adapter.token_file.read_text()}"
        assert old_token not in str(req.url) and new_token not in str(req.url)
        if req.url.path == "/api/status":
            return httpx.Response(200, json=next(states))
        if req.url.path == "/api/generate":
            assert json.loads(req.content) == {
                "prompt": "test", "steps": 4, "seconds": 2, "speed_mode": "quality", "reuse": 1,
                "size_profile": "custom-256x256", "first_frame_path": "/first.png", "seed": 42,
            }
            adapter.token_file.write_text(new_token)
            return httpx.Response(202, json={"ok": True})
        assert req.url.path == "/api/result/video"
        return httpx.Response(200, content=mp4)

    calls = transport(handler)
    updates = []

    async def progress(fraction, phase):
        updates.append((fraction, phase))

    await adapter.start(model)
    result = await adapter.invoke(model, request(
        model, prompt="test", steps=4, seconds=2, size="256x256", first_frame_path="/first.png", seed=42,
    ), progress=progress)
    assert Path(result.data["path"]).read_bytes() == mp4
    assert updates == [(0, "submitting video"), (0.25, "denoising"), (0.99, "downloading video")]
    await adapter.stop(model)
    assert calls[-1].url.path == "/api/result/video"
    assert not spawned


async def test_h3capp_busy_and_error_does_not_leak_token(h3capp, transport, caplog):
    adapter, model = h3capp
    token = adapter.token_file.read_text()
    busy = True

    async def handler(req):
        if req.url.path == "/api/status":
            return httpx.Response(200, json={"engine_state": "ready", "is_generating": busy})
        assert req.url.path == "/api/generate"
        return httpx.Response(400, json={"error": f"invalid parameter {token}"})

    calls = transport(handler)
    await adapter.start(model)
    with pytest.raises(AdapterBusyError, match="409"):
        await adapter.invoke(model, request(model, prompt="test"))
    assert all(req.method == "GET" for req in calls)
    busy = False
    with pytest.raises(AdapterOperationError, match="HTTP 400") as raised:
        await adapter.invoke(model, request(model, prompt="test"))
    assert token not in str(raised.value) and token not in caplog.text
    assert "[redacted]" in str(raised.value)
    await adapter.stop(model)
    assert [req.url.path for req in calls if req.method == "POST"] == ["/api/generate"]


async def test_h3capp_cancel_owned_generation_only(h3capp, transport):
    adapter, model = h3capp
    started = False
    generation = asyncio.Event()
    adapter.poll_interval = 0.001

    async def handler(req):
        nonlocal started
        if req.url.path == "/api/status":
            return httpx.Response(200, json={"engine_state": "ready", "is_generating": started})
        if req.url.path == "/api/generate":
            started = True
            generation.set()
            return httpx.Response(202, json={"ok": True})
        assert req.url.path == "/api/cancel"
        started = False
        return httpx.Response(200, json={"ok": True})

    calls = transport(handler)
    await adapter.start(model)
    task = asyncio.create_task(adapter.invoke(model, request(model, prompt="test")))
    await asyncio.wait_for(generation.wait(), 2)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    await adapter.stop(model)
    assert [req.url.path for req in calls if req.method == "POST"] == ["/api/generate", "/api/cancel"]


async def test_h3capp_crash_leaves_slot_evictable(h3capp, transport, monkeypatch):
    adapter, model = h3capp
    started = False

    async def handler(req):
        nonlocal started
        if req.url.path == "/api/generate":
            started = True
            return httpx.Response(202, json={"ok": True})
        assert req.url.path == "/api/status"
        if started:
            raise httpx.ConnectError("Connection refused")
        return httpx.Response(200, json={"engine_state": "ready"})

    async def no_app():
        return set()

    calls = transport(handler)
    monkeypatch.setattr(adapter, "_app_pids", no_app)
    await adapter.start(model)
    with pytest.raises(AdapterOperationError, match="ConnectError"):
        await adapter.invoke(model, request(model, prompt="test"))
    await adapter.stop(model)
    assert adapter._active_model is None
    assert [req.url.path for req in calls if req.method == "POST"] == ["/api/generate"]


@pytest.mark.parametrize("running_pid, should_quit", [(23456, True), (23457, False)])
async def test_h3capp_quits_only_its_launched_app(h3capp, transport, monkeypatch, running_pid, should_quit):
    adapter, model = h3capp
    launches = []
    pids = iter((set(), {23456}, {running_pid}))

    async def handler(req):
        if not launches:
            raise httpx.ConnectError("not running")
        return httpx.Response(200, json={"engine_state": "ready"})

    async def app_pids():
        return next(pids)

    async def run_helper(args):
        launches.append(args)
        assert all(adapter.token_file.read_text() not in arg for arg in args)
        return 0, b""

    transport(handler)
    monkeypatch.setattr(adapter, "_app_pids", app_pids)
    monkeypatch.setattr(adapter, "_run_helper", run_helper)
    await adapter.start(model)
    assert launches[0][:4] == ["/usr/bin/open", "-g", "-a", "/Applications/H3cApp.app"]
    assert f"TMPDIR={adapter.storage_cfg.outputs_root / 'tmp'}" in launches[0]
    await adapter.stop(model)
    assert any(args[0] == "/usr/bin/osascript" for args in launches) == should_quit
