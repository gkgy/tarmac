import json
import sys
from pathlib import Path
from uuid import uuid4

import httpx
import pytest
import yaml

from tarmac.adapters._local import reserve_managed_port
from tarmac.adapters.comfyui import ComfyUiAdapter
from tarmac.adapters.ocr import OcrAdapter
from tarmac.adapters.registry import build_default_adapters
from tarmac.adapters.splash import SplashAdapter
from tarmac.adapters.strata import StrataAdapter
from tarmac.core.scheduler import AdapterOperationError
from tarmac.models import InvokeRequest, ModelCatalog, ModelSpec


def spec(storage, adapter, modality, **config):
    path = storage.models_root / adapter.name
    path.mkdir(exist_ok=True)
    return ModelSpec(
        id="test-model", name="Test", path=path, engine=adapter.name, modality=modality,
        tier="warm", est_ram_gb=2, engine_config=config,
    )


def request(model, **payload):
    return InvokeRequest(model_id=model.id, payload=payload)


def test_registry_adds_all_sprint_3_engines(storage):
    registry = build_default_adapters(storage)
    for adapter in (StrataAdapter, SplashAdapter, ComfyUiAdapter, OcrAdapter):
        assert isinstance(registry.get(adapter.name), adapter)
    with reserve_managed_port() as first, reserve_managed_port() as second:
        assert 19100 <= first < second <= 19199


@pytest.mark.parametrize("ready", [True, False])
async def test_strata_managed_isolates_config_and_cleans_up(storage, transport, spawned, tmp_path, ready):
    source = tmp_path / "legacy.json"
    original = {"port": 18084, "log": str(tmp_path / "legacy.log"), "before_load": "legacy-hook",
                "model_name": "inkling"}
    source.write_text(json.dumps(original))
    adapter = StrataAdapter(storage)
    model = spec(storage, adapter, "vlm", config_file=str(source), startup_timeout=1 if ready else 0.05)

    async def http(req):
        if req.url.path == "/health":
            return httpx.Response(200 if ready else 503)
        assert req.url.path == "/v1/chat/completions"
        assert json.loads(req.content)["model"] == "inkling"
        return httpx.Response(200, json={"choices": [{"message": {"content": "OK"}}]})

    transport(http)
    if not ready:
        with pytest.raises(AdapterOperationError, match="readiness probe timed out"):
            await adapter.start(model)
        assert spawned[0][2].returncode is not None
        assert not list((storage.outputs_root / "tmp").glob("strata-*"))
        return

    await adapter.start(model)
    args, env, process = spawned[0]
    temp = Path(args[args.index("--config") + 1])
    try:
        config = json.loads(temp.read_text())
        assert 19100 <= config["port"] <= 19199 and str(config["port"]) in args
        assert Path(config["log"]).parent == storage.outputs_root / "logs"
        assert temp.is_relative_to(storage.outputs_root / "tmp")
        assert "before_load" not in config and not config["open_browser"]
        assert env["PYTHONPATH"].endswith("Strata.app/Contents/Resources/control")
        result = await adapter.invoke(model, request(model, messages=[{"role": "user", "content": "Hi"}]))
        assert result.data["choices"][0]["message"]["content"] == "OK"
    finally:
        await adapter.stop(model)
    assert process.returncode is not None
    assert not temp.exists()
    assert json.loads(source.read_text()) == original


async def test_strata_attach_is_read_only(storage, spawned, transport):
    async def http(req):
        assert (req.method, req.url.port, req.url.path) == ("GET", 8080, "/health")
        return httpx.Response(200)

    calls = transport(http)
    adapter = StrataAdapter(storage)
    model = spec(storage, adapter, "vlm", base_url="http://127.0.0.1:8080")
    await adapter.start(model)
    await adapter.stop(model)
    assert len(calls) == 1
    assert not spawned


@pytest.mark.parametrize("status", [200, 401, 403])
async def test_splash_attach_auth_discovery_and_chat(storage, spawned, transport, tmp_path, status):
    key = "unit-test-private-key"
    settings = tmp_path / "settings.json"
    settings.write_text(json.dumps({"auth": {"api_key": key}}))
    adapter = SplashAdapter(storage)
    model = spec(storage, adapter, "llm", api_key_file=str(settings), remote_model="external/model:Q8_0")

    async def http(req):
        assert req.headers["Authorization"] == f"Bearer {key}"
        assert req.url.port == 8000
        assert key not in str(req.url)
        if req.url.path == "/v1/models":
            return httpx.Response(status, json={"data": [{"id": "external/model:Q8_0"}], "secret": key})
        assert req.url.path == "/v1/chat/completions"
        assert json.loads(req.content)["model"] == "external/model:Q8_0"
        return httpx.Response(200, json={"choices": [{"message": {"content": "OK"}}]})

    calls = transport(http)
    if status != 200:
        with pytest.raises(AdapterOperationError, match="rejected authentication") as error:
            await adapter.start(model)
        assert key not in str(error.value)
        assert not spawned
        return
    await adapter.start(model)
    result = await adapter.invoke(model, request(model, messages=[{"role": "user", "content": "Hi"}]))
    assert result.data["choices"][0]["message"]["content"] == "OK"
    await adapter.stop(model)
    assert not spawned
    assert [req.method for req in calls] == ["GET", "POST"]


async def test_splash_managed_uses_external_state_and_no_secret_arguments(storage, transport, spawned, tmp_path):
    key = "unit-test-private-key"
    settings = tmp_path / "settings.json"
    settings.write_text(json.dumps({"auth": {"api_key": key}}))
    prepared = storage.models_root / ".resolved/test"
    prepared.mkdir(parents=True)
    (prepared / "model.json").touch()
    adapter = SplashAdapter(storage)
    model = spec(
        storage, adapter, "llm", managed=True, api_key_file=str(settings),
        remote_model="external/model:Q8_0", installation=str(tmp_path), prepared_model_path=str(prepared),
    )

    async def http(req):
        return httpx.Response(200, json={"data": [{"id": "external/model:Q8_0"}]})

    transport(http)
    await adapter.start(model)
    args, env, process = spawned[0]
    try:
        assert key not in " ".join(args)
        assert str(prepared) in args and args[args.index("--host") + 1] == "127.0.0.1"
        assert 19100 <= int(args[args.index("--port") + 1]) <= 19199
        assert env["SPLASH_API_KEY"] == key
        assert Path(env["HOME"]).is_relative_to(storage.outputs_root)
    finally:
        await adapter.stop(model)
    assert process.returncode is not None


def _splash_fixture(storage, tmp_path):
    key = "unit-test-private-key"
    settings = tmp_path / "settings.json"
    settings.write_text(json.dumps({"auth": {"api_key": key}}))
    prepared = storage.models_root / ".resolved/test-180"
    prepared.mkdir(parents=True, exist_ok=True)
    (prepared / "model.json").touch()
    return settings, prepared


@pytest.mark.parametrize("fallback", [False, True])
async def test_splash_180_options_on_both_launch_paths(storage, transport, spawned, tmp_path, monkeypatch, fallback):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    cfg = {
        "managed": True,
        "api_key_file": str(settings),
        "remote_model": "external/qwen4:Q6_K",
        "prepared_model_path": str(prepared),
        "context_size": 131072,
        "max_memory_gb": 38,
        "kv_format": " NVFP4 ",
        "ple_memory": "8G",
        "ple_file_cache": True,
        "expert_memory": "16G",
        "sparse_kv_memory": "1200M",
        "extra_args": ["--weights", "auto", "--state-format=bf16", "--disable-ane"],
    }
    if fallback:
        monkeypatch.setattr("tarmac.adapters.splash.INSTALLATION", tmp_path / "missing-splash")
        monkeypatch.setattr("tarmac.adapters.splash.shutil.which", lambda name: "/usr/local/bin/splash" if name == "splash" else None)
    else:
        cfg["installation"] = str(tmp_path)

    model = ModelSpec(
        id="splash-qwen4", name="Splash Qwen4", path=prepared, engine="splash", modality="vlm",
        tier="exclusive", est_ram_gb=32, idle_ttl_sec=300, source="splash", engine_config=cfg,
    )

    async def http(req):
        return httpx.Response(200, json={"data": [{"id": "external/qwen4:Q6_K"}]})

    transport(http)
    await adapter.start(model)
    args, _, _ = spawned[0]
    try:
        if fallback:
            assert args[:2] == ("/usr/local/bin/splash", "serve")
            assert args[args.index("--model-dir") + 1] == str(prepared)
            assert "--offline" in args
        else:
            assert args[1:3] == ("-m", "server.server")
            assert str(prepared) in args
        assert args[args.index("--idle-release") + 1] == "300"
        assert args[args.index("--max-context") + 1] == "131072"
        assert args[args.index("--max-memory") + 1] == str(38 * 1024**3)
        assert args[args.index("--kv-format") + 1] == "nvfp4"
        assert args[args.index("--ple-memory") + 1] == "8G"
        assert args[args.index("--ple-file-cache") + 1] == "on"
        assert args[args.index("--expert-memory") + 1] == "16G"
        assert args[args.index("--sparse-kv-memory") + 1] == "1200M"
        assert list(args[-4:]) == ["--weights", "auto", "--state-format=bf16", "--disable-ane"]
    finally:
        await adapter.stop(model)


@pytest.mark.parametrize(
    ("overrides", "expected_pairs"),
    [
        (
            {"kv_format": "int8", "ple_memory": "2048M", "ple_file_cache": False,
             "expert_memory": "auto", "sparse_kv_memory": "auto", "extra_args": []},
            [("--kv-format", "int8"), ("--ple-memory", "2048M"), ("--ple-file-cache", "off"),
             ("--expert-memory", "auto"), ("--sparse-kv-memory", "auto")],
        ),
        (
            {"kv_format": "BF16", "ple_memory": "off", "ple_file_cache": " ON ",
             "expert_memory": "OFF", "sparse_kv_memory": 1258291200},
            [("--kv-format", "bf16"), ("--ple-memory", "off"), ("--ple-file-cache", "on"),
             ("--expert-memory", "off"), ("--sparse-kv-memory", "1258291200")],
        ),
        (
            {"ple_memory": 8589934592, "ple_file_cache": "off"},
            [("--ple-memory", "8589934592"), ("--ple-file-cache", "off")],
        ),
        (
            {"ple_memory": "2.5G", "expert_memory": "16GiB", "sparse_kv_memory": "1.5G"},
            [("--ple-memory", "2.5G"), ("--expert-memory", "16GiB"), ("--sparse-kv-memory", "1.5G")],
        ),
        (
            {"kv_format": None, "ple_memory": None, "ple_file_cache": None,
             "expert_memory": None, "sparse_kv_memory": None, "extra_args": None},
            [],
        ),
    ],
)
async def test_splash_180_option_normalization(storage, transport, spawned, tmp_path, overrides, expected_pairs):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    model = spec(
        storage, adapter, "llm", managed=True, api_key_file=str(settings),
        remote_model="external/model:Q8_0", installation=str(tmp_path), prepared_model_path=str(prepared),
        startup_timeout=0.05, **overrides,
    )

    async def http(req):
        return httpx.Response(200, json={"data": [{"id": "external/model:Q8_0"}]})

    transport(http)
    await adapter.start(model)
    args, _, _ = spawned[0]
    try:
        for flag, value in expected_pairs:
            assert args[args.index(flag) + 1] == value
        if not expected_pairs:
            for flag in ("--kv-format", "--ple-memory", "--ple-file-cache", "--expert-memory", "--sparse-kv-memory"):
                assert flag not in args
    finally:
        await adapter.stop(model)


async def test_splash_180_yaml_catalog_roundtrip(storage, transport, spawned, tmp_path):
    settings, prepared = _splash_fixture(storage, tmp_path)
    raw = yaml.safe_load(f"""
models:
  - id: splash-qwen4-yaml
    name: Splash Qwen4 YAML
    modality: vlm
    engine: splash
    path: "{prepared}"
    est_ram_gb: 32
    tier: exclusive
    engine_config:
      managed: true
      api_key_file: "{settings}"
      installation: "{tmp_path}"
      prepared_model_path: "{prepared}"
      remote_model: "external/qwen4:Q6_K"
      kv_format: nvfp4
      ple_memory: 8G
      ple_file_cache: on
      expert_memory: 16G
      sparse_kv_memory: 1200M
      extra_args: ["--activations", "bf16"]
""")
    catalog = ModelCatalog.model_validate(raw)
    model = catalog.models[0]
    adapter = SplashAdapter(storage)

    async def http(req):
        return httpx.Response(200, json={"data": [{"id": "external/qwen4:Q6_K"}]})

    transport(http)
    await adapter.start(model)
    args, _, _ = spawned[0]
    try:
        assert args[args.index("--kv-format") + 1] == "nvfp4"
        assert args[args.index("--ple-memory") + 1] == "8G"
        assert args[args.index("--ple-file-cache") + 1] == "on"
        assert args[args.index("--expert-memory") + 1] == "16G"
        assert args[args.index("--sparse-kv-memory") + 1] == "1200M"
        assert list(args[-2:]) == ["--activations", "bf16"]
    finally:
        await adapter.stop(model)


@pytest.mark.parametrize(
    ("overrides", "match"),
    [
        ({"kv_format": "fp16"}, "kv_format"),
        ({"kv_format": ""}, "kv_format"),
        ({"kv_format": 4}, "kv_format"),
        ({"kv_format": True}, "kv_format"),
        ({"ple_memory": ""}, "ple_memory"),
        ({"ple_memory": "0"}, "ple_memory"),
        ({"ple_memory": "0G"}, "ple_memory"),
        ({"ple_memory": "-8G"}, "ple_memory"),
        ({"ple_memory": "8T"}, "ple_memory"),
        ({"ple_memory": "2.5"}, "ple_memory"),
        ({"ple_memory": "invalid"}, "ple_memory"),
        ({"ple_memory": 0}, "ple_memory"),
        ({"ple_memory": -1}, "ple_memory"),
        ({"ple_memory": 2.5}, "ple_memory"),
        ({"ple_memory": True}, "ple_memory"),
        ({"ple_memory": False}, "ple_memory"),
        ({"ple_file_cache": ""}, "ple_file_cache"),
        ({"ple_file_cache": "true"}, "ple_file_cache"),
        ({"ple_file_cache": "yes"}, "ple_file_cache"),
        ({"ple_file_cache": 1}, "ple_file_cache"),
        ({"ple_file_cache": 0}, "ple_file_cache"),
        ({"expert_memory": ""}, "expert_memory"),
        ({"expert_memory": "-16G"}, "expert_memory"),
        ({"expert_memory": "invalid"}, "expert_memory"),
        ({"expert_memory": True}, "expert_memory"),
        ({"sparse_kv_memory": "off"}, "sparse_kv_memory"),
        ({"sparse_kv_memory": ""}, "sparse_kv_memory"),
        ({"sparse_kv_memory": "0"}, "sparse_kv_memory"),
        ({"sparse_kv_memory": False}, "sparse_kv_memory"),
        ({"extra_args": "--disable-ane"}, "extra_args"),
        ({"extra_args": [123]}, "extra_args"),
        ({"extra_args": [None]}, "extra_args"),
        ({"extra_args": [""]}, "extra_args"),
        ({"extra_args": ["   "]}, "extra_args"),
        ({"extra_args": ["--weights", ""]}, "extra_args"),
        ({"extra_args": ["--weights="]}, "extra_args"),
        ({"extra_args": ["--"]}, "extra_args"),
        ({"extra_args": ["-c", "x"]}, "extra_args"),
        ({"extra_args": ["/etc/passwd"]}, "positional"),
        ({"extra_args": ["--weights", "auto", "stray"]}, "positional"),
        ({"extra_args": ["--weights=auto", "stray"]}, "positional"),
        ({"extra_args": ["--weights", "auto; rm -rf /"]}, "disallowed characters"),
        ({"extra_args": ["--weights", "$(whoami)"]}, "disallowed characters"),
        ({"extra_args": ["--weights", "auto|cat"]}, "disallowed characters"),
        ({"extra_args": ["--weights", "auto&id"]}, "disallowed characters"),
        ({"extra_args": ["--weights", "`id`"]}, "disallowed characters"),
        ({"extra_args": ["--weights", "auto\n--api-key=x"]}, "disallowed characters"),
        ({"extra_args": ["--weights", "auto\x00"]}, "disallowed characters"),
        ({"extra_args": ["--api-key", "secret"]}, "managed option --api-key"),
        ({"extra_args": ["--api-key=secret"]}, "managed option --api-key"),
        ({"extra_args": ["--host", "0.0.0.0"]}, "managed option --host"),
        ({"extra_args": ["--port=8000"]}, "managed option --port"),
        ({"extra_args": ["--binary", "/bin/sh"]}, "managed option --binary"),
        ({"extra_args": ["--model", "other/model"]}, "managed option --model"),
        ({"extra_args": ["--model-dir", "/tmp"]}, "managed option --model-dir"),
        ({"extra_args": ["--max-cache-disk", "16G"]}, "managed option --max-cache-disk"),
        ({"extra_args": ["--persistent-cache"]}, "managed option --persistent-cache"),
        ({"extra_args": ["--cache-dir", "/tmp/cache"]}, "managed option --cache-dir"),
        ({"extra_args": ["--no-webui"]}, "managed option --no-webui"),
        ({"extra_args": ["--offline"]}, "managed option --offline"),
        ({"extra_args": ["--serve-record", "/tmp/rec"]}, "managed option --serve-record"),
        ({"extra_args": ["--help"]}, "managed option --help"),
        ({"kv_format": "nvfp4", "extra_args": ["--kv-format", "bf16"]}, "conflicts with configured option --kv-format"),
        ({"ple_memory": "8G", "extra_args": ["--ple-memory=2G"]}, "conflicts with configured option --ple-memory"),
        ({"ple_file_cache": True, "extra_args": ["--ple-file-cache", "off"]}, "conflicts with configured option --ple-file-cache"),
        ({"expert_memory": "16G", "extra_args": ["--expert-memory", "auto"]}, "conflicts with configured option --expert-memory"),
        ({"sparse_kv_memory": "1200M", "extra_args": ["--sparse-kv-memory", "auto"]}, "conflicts with configured option --sparse-kv-memory"),
        ({"context_size": 131072, "extra_args": ["--max-context", "65536"]}, "conflicts with configured option --max-context"),
        ({"max_memory_gb": 38, "extra_args": ["--max-memory", "28G"]}, "conflicts with configured option --max-memory"),
    ],
)
async def test_splash_180_rejects_invalid_and_conflicting_options(storage, spawned, tmp_path, overrides, match):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    model = spec(
        storage, adapter, "llm", managed=True, api_key_file=str(settings),
        remote_model="external/model:Q8_0", installation=str(tmp_path), prepared_model_path=str(prepared),
        startup_timeout=0.05, **overrides,
    )
    with pytest.raises(AdapterOperationError, match=match) as exc:
        await adapter.start(model)
    assert model.id in str(exc.value)
    assert not spawned


async def test_splash_180_rejects_idle_release_conflict(storage, spawned, tmp_path):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    model = ModelSpec(
        id="splash-idle", name="Splash Idle", path=prepared, engine="splash", modality="llm",
        tier="exclusive", est_ram_gb=32, idle_ttl_sec=300, source="splash",
        engine_config={
            "managed": True, "api_key_file": str(settings), "installation": str(tmp_path),
            "prepared_model_path": str(prepared), "remote_model": "external/model:Q8_0",
            "extra_args": ["--idle-release", "60"],
        },
    )
    with pytest.raises(AdapterOperationError, match="conflicts with configured option --idle-release"):
        await adapter.start(model)
    assert not spawned


@pytest.mark.parametrize("fallback", [False, True])
async def test_splash_disk_cache_defaults_keep_zero_and_no_persistent_flags(
    storage, transport, spawned, tmp_path, monkeypatch, fallback,
):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    cfg = {
        "managed": True,
        "api_key_file": str(settings),
        "remote_model": "external/qwen4:Q6_K",
        "prepared_model_path": str(prepared),
    }
    if fallback:
        monkeypatch.setattr("tarmac.adapters.splash.INSTALLATION", tmp_path / "missing-splash")
        monkeypatch.setattr("tarmac.adapters.splash.shutil.which", lambda name: "/usr/local/bin/splash" if name == "splash" else None)
    else:
        cfg["installation"] = str(tmp_path)
    model = ModelSpec(
        id="splash-default-cache", name="Splash Default Cache", path=prepared, engine="splash", modality="vlm",
        tier="exclusive", est_ram_gb=32, engine_config=cfg,
    )
    async def http(req):
        return httpx.Response(200, json={"data": [{"id": "external/qwen4:Q6_K"}]})

    transport(http)
    await adapter.start(model)
    args, _, _ = spawned[0]
    try:
        assert args.count("--max-cache-disk") == 1
        assert args[args.index("--max-cache-disk") + 1] == "0"
        assert "--persistent-cache" not in args
        assert "--cache-dir" not in args
        assert "--cache-history-spacing" not in args
        assert not (storage.outputs_root / "splash-prefix-cache").exists()
    finally:
        await adapter.stop(model)


@pytest.mark.parametrize("fallback", [False, True])
async def test_splash_persistent_cache_default_dir_and_spacing(
    storage, transport, spawned, tmp_path, monkeypatch, fallback,
):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    cfg = {
        "managed": True,
        "api_key_file": str(settings),
        "remote_model": "external/qwen4:Q6_K",
        "prepared_model_path": str(prepared),
        "max_cache_disk": "16G",
        "persistent_cache": True,
        "cache_history_spacing": "4K",
    }
    if fallback:
        monkeypatch.setattr("tarmac.adapters.splash.INSTALLATION", tmp_path / "missing-splash")
        monkeypatch.setattr("tarmac.adapters.splash.shutil.which", lambda name: "/usr/local/bin/splash" if name == "splash" else None)
    else:
        cfg["installation"] = str(tmp_path)
    model = ModelSpec(
        id="splash-qwen4-cache", name="Splash Cache", path=prepared, engine="splash", modality="vlm",
        tier="exclusive", est_ram_gb=32, engine_config=cfg,
    )
    async def http(req):
        return httpx.Response(200, json={"data": [{"id": "external/qwen4:Q6_K"}]})

    transport(http)
    await adapter.start(model)
    args, _, _ = spawned[0]
    expected_dir = (storage.outputs_root / "splash-prefix-cache" / model.id).resolve()
    try:
        assert args.count("--max-cache-disk") == 1
        assert args[args.index("--max-cache-disk") + 1] == "16G"
        assert "--persistent-cache" in args
        assert args[args.index("--cache-dir") + 1] == str(expected_dir)
        assert expected_dir.is_dir()
        assert args[args.index("--cache-history-spacing") + 1] == "4K"
    finally:
        await adapter.stop(model)


@pytest.mark.parametrize(
    ("overrides", "expected_disk", "expect_persistent", "expected_spacing"),
    [
        ({"max_cache_disk": "0"}, "0", False, None),
        ({"max_cache_disk": " 0 "}, "0", False, None),
        ({"max_cache_disk": 0}, "0", False, None),
        ({"max_cache_disk": "auto"}, "auto", False, None),
        ({"max_cache_disk": " AUTO ", "persistent_cache": False}, "auto", False, None),
        ({"max_cache_disk": "8192M"}, "8192M", False, None),
        ({"max_cache_disk": 17179869184, "persistent_cache": True, "cache_history_spacing": 8192}, "17179869184", True, "8192"),
        ({"max_cache_disk": "2.5G", "persistent_cache": True, "cache_history_spacing": " 16k "}, "2.5G", True, "16K"),
        ({"max_cache_disk": "16GiB", "cache_history_spacing": "1M"}, "16GiB", False, "1M"),
    ],
)
async def test_splash_disk_cache_normalization(
    storage, transport, spawned, tmp_path, overrides, expected_disk, expect_persistent, expected_spacing,
):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    model = spec(
        storage, adapter, "llm", managed=True, api_key_file=str(settings),
        remote_model="external/model:Q8_0", installation=str(tmp_path), prepared_model_path=str(prepared),
        startup_timeout=0.05, **overrides,
    )
    async def http(req):
        return httpx.Response(200, json={"data": [{"id": "external/model:Q8_0"}]})

    transport(http)
    await adapter.start(model)
    args, _, _ = spawned[0]
    try:
        assert args.count("--max-cache-disk") == 1
        assert args[args.index("--max-cache-disk") + 1] == expected_disk
        if expect_persistent:
            assert "--persistent-cache" in args
            assert "--cache-dir" in args
        else:
            assert "--persistent-cache" not in args
            assert "--cache-dir" not in args
        if expected_spacing is None:
            assert "--cache-history-spacing" not in args
        else:
            assert args[args.index("--cache-history-spacing") + 1] == expected_spacing
    finally:
        await adapter.stop(model)


async def test_splash_persistent_cache_custom_dir_created(storage, transport, spawned, tmp_path):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    custom_dir = storage.caches_root / "splash-custom" / "qwen4"
    model = spec(
        storage, adapter, "llm", managed=True, api_key_file=str(settings),
        remote_model="external/model:Q8_0", installation=str(tmp_path), prepared_model_path=str(prepared),
        max_cache_disk="auto", persistent_cache=True, cache_dir=str(custom_dir),
    )
    async def http(req):
        return httpx.Response(200, json={"data": [{"id": "external/model:Q8_0"}]})

    transport(http)
    await adapter.start(model)
    args, _, _ = spawned[0]
    try:
        assert args[args.index("--max-cache-disk") + 1] == "auto"
        assert "--persistent-cache" in args
        assert args[args.index("--cache-dir") + 1] == str(custom_dir.resolve())
        assert custom_dir.is_dir()
    finally:
        await adapter.stop(model)


@pytest.mark.parametrize(
    ("overrides", "match"),
    [
        ({"max_cache_disk": True}, "max_cache_disk"),
        ({"max_cache_disk": False}, "max_cache_disk"),
        ({"max_cache_disk": ""}, "max_cache_disk"),
        ({"max_cache_disk": "off"}, "max_cache_disk"),
        ({"max_cache_disk": "0G"}, "max_cache_disk"),
        ({"max_cache_disk": "-16G"}, "max_cache_disk"),
        ({"max_cache_disk": -1}, "max_cache_disk"),
        ({"max_cache_disk": 2.5}, "max_cache_disk"),
        ({"max_cache_disk": "16T"}, "max_cache_disk"),
        ({"max_cache_disk": "2.5"}, "max_cache_disk"),
        ({"max_cache_disk": "invalid"}, "max_cache_disk"),
        ({"persistent_cache": "true", "max_cache_disk": "16G"}, "persistent_cache"),
        ({"persistent_cache": 1, "max_cache_disk": "16G"}, "persistent_cache"),
        ({"persistent_cache": True}, "persistent_cache.*max_cache_disk|max_cache_disk"),
        ({"persistent_cache": True, "max_cache_disk": None}, "max_cache_disk"),
        ({"persistent_cache": True, "max_cache_disk": "0"}, "max_cache_disk"),
        ({"persistent_cache": True, "max_cache_disk": 0}, "max_cache_disk"),
        ({"cache_dir": "/tmp/splash-cache"}, "cache_dir.*persistent_cache|persistent_cache"),
        ({"persistent_cache": False, "max_cache_disk": "16G", "cache_dir": "/tmp/splash-cache"}, "persistent_cache"),
        ({"persistent_cache": True, "max_cache_disk": "16G", "cache_dir": ""}, "cache_dir"),
        ({"persistent_cache": True, "max_cache_disk": "16G", "cache_dir": 123}, "cache_dir"),
        ({"persistent_cache": True, "max_cache_disk": "16G", "cache_dir": "relative/cache"}, "cache_dir"),
        ({"persistent_cache": True, "max_cache_disk": "16G", "cache_dir": "/tmp/outside-external-root"}, "cache_dir"),
        ({"cache_history_spacing": "4K"}, "cache_history_spacing.*max_cache_disk|max_cache_disk"),
        ({"cache_history_spacing": "8K", "max_cache_disk": "0"}, "cache_history_spacing.*max_cache_disk|max_cache_disk"),
        ({"cache_history_spacing": True, "max_cache_disk": "16G"}, "cache_history_spacing"),
        ({"cache_history_spacing": 2048, "max_cache_disk": "16G"}, "cache_history_spacing"),
        ({"cache_history_spacing": 2000000, "max_cache_disk": "16G"}, "cache_history_spacing"),
        ({"cache_history_spacing": "2K", "max_cache_disk": "16G"}, "cache_history_spacing"),
        ({"cache_history_spacing": "2M", "max_cache_disk": "16G"}, "cache_history_spacing"),
        ({"cache_history_spacing": "8G", "max_cache_disk": "16G"}, "cache_history_spacing"),
        ({"cache_history_spacing": "4.5K", "max_cache_disk": "16G"}, "cache_history_spacing"),
        ({"cache_history_spacing": "-8K", "max_cache_disk": "16G"}, "cache_history_spacing"),
        ({"cache_history_spacing": "", "max_cache_disk": "16G"}, "cache_history_spacing"),
        ({"max_cache_disk": "16G", "cache_history_spacing": "4K", "extra_args": ["--cache-history-spacing", "8K"]},
         "managed option --cache-history-spacing"),
        ({"extra_args": ["--cache-history-spacing", "4K"]}, "managed option --cache-history-spacing"),
        ({"max_cache_disk": "１６G"}, "max_cache_disk"),
        ({"max_cache_disk": "9" * 4301}, "max_cache_disk"),
        ({"max_cache_disk": "16G", "cache_history_spacing": "８K"}, "cache_history_spacing"),
        ({"max_cache_disk": "16G", "cache_history_spacing": "４０９６"}, "cache_history_spacing"),
        ({"max_cache_disk": "16G", "cache_history_spacing": "9" * 4301}, "cache_history_spacing"),
        ({"max_cache_disk": "16G", "cache_history_spacing": "9" * 4301 + "K"}, "cache_history_spacing"),
        ({"ple_memory": "８G"}, "ple_memory"),
        ({"ple_memory": "9" * 4301}, "ple_memory"),
    ],
)
async def test_splash_disk_cache_rejects_invalid_options(storage, spawned, tmp_path, overrides, match):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    model = spec(
        storage, adapter, "llm", managed=True, api_key_file=str(settings),
        remote_model="external/model:Q8_0", installation=str(tmp_path), prepared_model_path=str(prepared),
        startup_timeout=0.05, **overrides,
    )
    with pytest.raises(AdapterOperationError, match=match) as exc:
        await adapter.start(model)
    assert model.id in str(exc.value)
    assert not spawned


async def test_splash_cache_dir_rejects_traversal_root_file_and_stray_creation(storage, spawned, tmp_path):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    regular_file = storage.caches_root / "not-a-dir"
    regular_file.parent.mkdir(parents=True, exist_ok=True)
    regular_file.write_text("file")
    bad_dirs = [
        str(storage.caches_root / ".." / "escape"),
        str(storage.external_root),
        str(regular_file),
        str(storage.caches_root / "bad;dir"),
        f"{storage.caches_root / 'newline-dir'}\n",
    ]
    for bad in bad_dirs:
        model = spec(
            storage, adapter, "llm", managed=True, api_key_file=str(settings),
            remote_model="external/model:Q8_0", installation=str(tmp_path), prepared_model_path=str(prepared),
            max_cache_disk="16G", persistent_cache=True, cache_dir=bad, startup_timeout=0.05,
        )
        with pytest.raises(AdapterOperationError, match="cache_dir"):
            await adapter.start(model)
    # Invalid extra_args must fail before creating a persistent cache directory.
    untouched = storage.caches_root / "should-not-be-created"
    model = spec(
        storage, adapter, "llm", managed=True, api_key_file=str(settings),
        remote_model="external/model:Q8_0", installation=str(tmp_path), prepared_model_path=str(prepared),
        max_cache_disk="16G", persistent_cache=True, cache_dir=str(untouched),
        extra_args=["--api-key", "secret"],
    )
    with pytest.raises(AdapterOperationError, match="managed option --api-key"):
        await adapter.start(model)
    assert not untouched.exists()
    assert not spawned


async def test_splash_cache_dir_rejects_symlink_loop_and_non_dir_ancestor(storage, spawned, tmp_path):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    storage.caches_root.mkdir(parents=True, exist_ok=True)
    loop_a = storage.caches_root / "loop_a"
    loop_b = storage.caches_root / "loop_b"
    loop_a.symlink_to(loop_b)
    loop_b.symlink_to(loop_a)
    ancestor_file = storage.caches_root / "ancestor-file"
    ancestor_file.write_text("not a dir")
    for bad in (loop_a, loop_a / "sub", ancestor_file / "sub"):
        model = spec(
            storage, adapter, "llm", managed=True, api_key_file=str(settings),
            remote_model="external/model:Q8_0", installation=str(tmp_path), prepared_model_path=str(prepared),
            max_cache_disk="16G", persistent_cache=True, cache_dir=str(bad), startup_timeout=0.05,
        )
        with pytest.raises(AdapterOperationError, match="cache_dir"):
            await adapter.start(model)
    assert not spawned


@pytest.mark.parametrize(
    ("overrides", "match"),
    [
        ({"extra_args": ["--cache-di", "/tmp/escaped"]}, "managed option --cache-dir"),
        ({"extra_args": ["--cache-di=/tmp/escaped"]}, "managed option --cache-dir"),
        ({"extra_args": ["--persistent-c"]}, "managed option --persistent-cache"),
        ({"extra_args": ["--api-k", "secret"]}, "managed option --api-key"),
        ({"extra_args": ["--max-cache-di", "16G"]}, "managed option --max-cache-disk"),
        ({"extra_args": ["--cache-history-sp", "4K"]}, "managed option --cache-history-spacing"),
        ({"max_memory_gb": 38, "extra_args": ["--max-mem", "28G"]}, "conflicts with configured option --max-memory"),
        ({"kv_format": "nvfp4", "extra_args": ["--kv-for", "bf16"]}, "conflicts with configured option --kv-format"),
        ({"extra_args": ["--strict-think=true"]}, "boolean flag --strict-thinking"),
        ({"extra_args": ["--strict-think", "true"]}, "positional"),
        ({"extra_args": ["--disable-a=1"]}, "boolean flag --disable-ane"),
    ],
)
async def test_splash_extra_args_blocks_argparse_prefix_abbreviations(storage, spawned, tmp_path, overrides, match):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    model = spec(
        storage, adapter, "llm", managed=True, api_key_file=str(settings),
        remote_model="external/model:Q8_0", installation=str(tmp_path), prepared_model_path=str(prepared),
        startup_timeout=0.05, **overrides,
    )
    with pytest.raises(AdapterOperationError, match=match) as exc:
        await adapter.start(model)
    assert model.id in str(exc.value)
    assert not spawned


@pytest.mark.parametrize(
    ("extra_args", "match"),
    [
        (["--thinking-token-budget"], "requires a value"),
        (["--thinking-token-budget", "--strict-thinking"], "requires a value"),
        (["--weights", "--state-format=bf16"], "requires a value"),
        (["--strict-thinking", "--weights"], "requires a value"),
    ],
)
async def test_splash_extra_args_rejects_missing_option_values(storage, spawned, tmp_path, extra_args, match):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    model = spec(
        storage, adapter, "llm", managed=True, api_key_file=str(settings),
        remote_model="external/model:Q8_0", installation=str(tmp_path), prepared_model_path=str(prepared),
        extra_args=extra_args, startup_timeout=0.05,
    )
    with pytest.raises(AdapterOperationError, match=match) as exc:
        await adapter.start(model)
    assert model.id in str(exc.value)
    assert not spawned


@pytest.mark.parametrize(
    "extra_args",
    [
        ["--strict-thinking"],
        ["--strict-thinking", "--weights", "auto"],
        ["--weights", "auto", "--strict-thinking", "--disable-ane"],
        ["--allow-idle-sleep", "--recalibrate-ane"],
        ["--max-cache-disk-writes", "200G", "--served-model-name", "alias", "--cached-states", "exact"],
    ],
)
async def test_splash_extra_args_accepts_boolean_switches(storage, transport, spawned, tmp_path, extra_args):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    model = spec(
        storage, adapter, "llm", managed=True, api_key_file=str(settings),
        remote_model="external/model:Q8_0", installation=str(tmp_path), prepared_model_path=str(prepared),
        extra_args=extra_args,
    )
    async def http(req):
        return httpx.Response(200, json={"data": [{"id": "external/model:Q8_0"}]})

    transport(http)
    await adapter.start(model)
    args, _, _ = spawned[0]
    try:
        assert list(args[-len(extra_args):]) == extra_args
    finally:
        await adapter.stop(model)


@pytest.mark.parametrize(
    ("extra_args", "match"),
    [
        (["--strict-thinking", "true"], "positional"),
        (["--strict-thinking", "stray"], "positional"),
        (["--strict-thinking=true"], "boolean flag --strict-thinking"),
        (["--disable-ane", "1"], "positional"),
        (["--disable-ane=true"], "boolean flag --disable-ane"),
        (["--allow-idle-sleep", "yes"], "positional"),
    ],
)
async def test_splash_extra_args_rejects_values_for_boolean_switches(storage, spawned, tmp_path, extra_args, match):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    model = spec(
        storage, adapter, "llm", managed=True, api_key_file=str(settings),
        remote_model="external/model:Q8_0", installation=str(tmp_path), prepared_model_path=str(prepared),
        extra_args=extra_args, startup_timeout=0.05,
    )
    with pytest.raises(AdapterOperationError, match=match):
        await adapter.start(model)
    assert not spawned


async def test_splash_managed_client_aliases_route_to_server_alias(storage, transport, spawned, tmp_path):
    settings, prepared = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    remote = "synthetic0x/Qwen4-35B-A3B-Heretic-GGUF:Q6_K"
    model = ModelSpec(
        id="splash-qwen4-35b-a3b-q6k", name="Splash Qwen4", path=prepared, engine="splash", modality="vlm",
        tier="exclusive", est_ram_gb=32,
        engine_config={
            "managed": True, "api_key_file": str(settings), "installation": str(tmp_path),
            "prepared_model_path": str(prepared), "remote_model": remote,
            "client_aliases": ["qwen4-35b-splash", "qwen4-35b-a3b-splash"],
        },
    )
    seen_models: list[str] = []

    async def http(req):
        if req.url.path == "/v1/models":
            return httpx.Response(200, json={"data": [{"id": remote}]})
        body = json.loads(req.content)
        seen_models.append(body["model"])
        if body["model"] != remote:
            return httpx.Response(404, json={"error": {"code": "model_not_found"}})
        if body.get("stream"):
            return httpx.Response(
                200,
                headers={"content-type": "text/event-stream"},
                content=b'data: {"choices":[{"delta":{"content":"ok"}}]}\n\ndata: [DONE]\n\n',
            )
        return httpx.Response(200, json={"choices": [{"message": {"content": "OK"}}]})

    transport(http)
    await adapter.start(model)
    try:
        for chat_alias in ("qwen4-35b-splash", None):
            req = InvokeRequest(
                model_id=model.id,
                chat_alias=chat_alias,
                payload={"messages": [{"role": "user", "content": "Hi"}]},
            )
            result = await adapter.invoke(model, req)
            assert result.data["choices"][0]["message"]["content"] == "OK"
            async with adapter.stream_invoke(model, req) as chunks:
                streamed = b"".join([chunk async for chunk in chunks])
            assert b"data: [DONE]" in streamed
        assert seen_models == [remote, remote, remote, remote]
    finally:
        await adapter.stop(model)


@pytest.mark.parametrize("managed_cfg", [{}, {"managed": False}])
async def test_splash_attached_client_aliases_preserve_passthrough(storage, transport, spawned, tmp_path, managed_cfg):
    settings, _ = _splash_fixture(storage, tmp_path)
    adapter = SplashAdapter(storage)
    remote = "JonathanColetti/Qwen3.8-27B-Uncensored-GGUF:Q8_0"
    model = spec(
        storage, adapter, "vlm", api_key_file=str(settings), remote_model=remote,
        client_aliases=["qwen-uncensored-splash", "qwen-uncensored-splash-no-thinking"],
        **managed_cfg,
    )
    seen_models: list[str] = []

    async def http(req):
        if req.url.path == "/v1/models":
            return httpx.Response(200, json={"data": [{"id": remote}]})
        body = json.loads(req.content)
        seen_models.append(body["model"])
        if body.get("stream"):
            return httpx.Response(
                200,
                headers={"content-type": "text/event-stream"},
                content=b'data: {"choices":[{"delta":{"content":"ok"}}]}\n\ndata: [DONE]\n\n',
            )
        return httpx.Response(200, json={"choices": [{"message": {"content": "OK"}}]})

    transport(http)
    await adapter.start(model)
    try:
        alias_req = InvokeRequest(
            model_id=model.id,
            chat_alias="qwen-uncensored-splash-no-thinking",
            payload={"messages": [{"role": "user", "content": "Hi"}]},
        )
        await adapter.invoke(model, alias_req)
        async with adapter.stream_invoke(model, alias_req) as chunks:
            _ = [chunk async for chunk in chunks]

        direct_req = InvokeRequest(
            model_id=model.id, chat_alias=None,
            payload={"messages": [{"role": "user", "content": "Hi"}]},
        )
        await adapter.invoke(model, direct_req)

        branding_req = InvokeRequest(
            model_id=model.id, chat_alias="Qwen3.8 Display Alias",
            payload={"messages": [{"role": "user", "content": "Hi"}]},
        )
        await adapter.invoke(model, branding_req)

        assert seen_models == [
            "qwen-uncensored-splash-no-thinking",
            "qwen-uncensored-splash-no-thinking",
            remote,
            remote,
        ]
    finally:
        await adapter.stop(model)
    assert not spawned


@pytest.mark.parametrize("escape", [False, True])
async def test_comfy_workflow_and_output_validation(storage, transport, spawned, tmp_path, escape):
    extra_paths = tmp_path / "extra.yaml"
    extra_paths.write_text("{}")
    adapter = ComfyUiAdapter(storage)
    model = spec(storage, adapter, "image", extra_model_paths=str(extra_paths), installation=str(tmp_path))
    prompt_id = str(uuid4())
    workflow = {"1": {"class_type": "EmptyImage", "inputs": {"width": 128}}}
    filename = Path("render.png") if not escape else tmp_path / "escape.png"
    artifact = storage.outputs_root / "comfyui" / filename

    async def http(req):
        if req.url.path == "/system_stats":
            return httpx.Response(200, json={"system": {"argv": spawned[0][0]}})
        if req.url.path == "/prompt":
            submission = json.loads(req.content)
            assert submission["prompt"]["1"]["inputs"]["width"] == 32 and submission["prompt_id"]
            return httpx.Response(200, json={"prompt_id": prompt_id})
        if req.url.path == f"/history/{prompt_id}":
            return httpx.Response(200, json={prompt_id: {
                "status": {"status_str": "success", "completed": True},
                "outputs": {"1": {"images": [{"filename": str(filename), "type": "output"}]}},
            }})
        assert req.url.path == "/free"
        assert json.loads(req.content) == {"unload_models": True, "free_memory": True}
        return httpx.Response(200)

    calls = transport(http)
    await adapter.start(model)
    artifact.write_bytes(b"image")
    args, _, process = spawned[0]
    updates = []

    async def update(progress, phase):
        updates.append((progress, phase))

    workflow_file = tmp_path / "workflow.json"
    workflow_file.write_text(json.dumps(workflow))
    invoke = request(model, workflow_path=str(workflow_file), overrides={"1": {"width": 32}})
    try:
        for flag in ("--temp-directory", "--output-directory", "--input-directory", "--user-directory"):
            assert Path(args[args.index(flag) + 1]).is_relative_to(storage.outputs_root)
        assert args[args.index("--database-url") + 1] == "sqlite:///:memory:"
        if escape:
            with pytest.raises(AdapterOperationError, match="unsafe ComfyUI output"):
                await adapter.invoke(model, invoke)
        else:
            result = await adapter.invoke(model, invoke, progress=update)
            assert result.data["data"] == [{"path": str(artifact)}]
            assert result.data["prompt_id"] == prompt_id
            assert updates[-1][0] == 1.0
        assert json.loads(workflow_file.read_text())["1"]["inputs"]["width"] == 128
    finally:
        await adapter.stop(model)
    assert calls[-1].url.path == "/free" and process.returncode is not None


async def test_ocr_worker_input_isolated_and_cleaned(storage, monkeypatch):
    adapter = OcrAdapter(storage)
    model = spec(storage, adapter, "ocr", python_executable=sys.executable)
    observed = {}

    async def run_command(spec, argv, *, stdin):
        assert spec == model and argv[0] == sys.executable and argv[2] == str(model.path)
        input_file = Path(json.loads(stdin)["path"])
        assert input_file.read_bytes() == b"uploaded-image"
        assert json.loads(stdin)["prompt"] == "Table Recognition:"
        output = Path(argv[3])
        assert input_file.parent == output.parent
        assert output.is_relative_to(storage.outputs_root / "tmp")
        output.write_text('{"text": "text from image"}')
        observed.update(input=input_file, output=output)

    monkeypatch.setattr(adapter, "run_command", run_command)
    await adapter.start(model)
    result = await adapter.invoke(model, request(model, image=b"uploaded-image", prompt="Table Recognition:"))
    assert result.data == {"text": "text from image"}
    assert all(not path.exists() for path in observed.values())
    with pytest.raises(AdapterOperationError, match="local image path or uploaded image"):
        await adapter.invoke(model, request(model, path="also.png", image=b"image"))
    await adapter.stop(model)
