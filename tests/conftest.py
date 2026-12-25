import asyncio
import sys
from pathlib import Path

import httpx
import pytest

from tarmac.adapters.mock import MockAdapter
from tarmac.adapters.registry import AdapterRegistry
from tarmac.config import load_tarmac_config
from tarmac.core import external
from tarmac.models import MemorySnapshot, ModelCatalog, ModelSpec, VolumeStatus


@pytest.fixture(autouse=True)
def isolate_legacy_ports(monkeypatch, tmp_path):
    monkeypatch.setenv("HOME", str(tmp_path / "user-home"))
    monkeypatch.setenv("TARMAC_RUNTIME_DIR", str(tmp_path / "runtime"))
    monkeypatch.setattr(external, "LEGACY_PORTS", {})


@pytest.fixture
def config(tmp_path):
    config = load_tarmac_config()
    config.database.path = tmp_path / "tarmac.sqlite3"
    root = tmp_path / "volume"
    config.storage.external_root = root
    config.storage.models_root = root / "models"
    config.storage.caches_root = root / "caches"
    config.storage.outputs_root = root / "outputs"
    config.memory.drain_timeout_sec = 0.1
    return config


@pytest.fixture
def memory():
    return MemorySnapshot(
        total_gb=64, used_gb=6, available_gb=58, wired_gb=3,
        swap_used_gb=0, swap_total_gb=0, pressure_level="normal",
    )


class Guard:
    mounted = True

    def status(self):
        return VolumeStatus(mounted=self.mounted, healthy=self.mounted, message="test volume")


@pytest.fixture
def guard():
    return Guard()


@pytest.fixture
def catalog(tmp_path):
    entries = [
        ("micro", "asr", "micro", 2.5, 0),
        ("micro-2", "asr", "micro", 1, 0),
        ("warm-a", "llm", "warm", 20, 10),
        ("warm-b", "vlm", "warm", 14, 10),
        ("warm-c", "llm", "warm", 12, 10),
        ("exclusive", "image", "exclusive", 33, 10),
        ("minimax-h3-image", "image", "exclusive", 28, 10),
        ("video", "video", "exclusive", 30, 10),
        ("speech", "tts", "warm", 3.5, 10),
        ("ocr", "ocr", "warm", 4.5, 10),
    ]
    return ModelCatalog(models=[
        ModelSpec(id=key, name=key, modality=modality, engine="mock", path=tmp_path / key,
                  est_ram_gb=ram, tier=tier, idle_ttl_sec=ttl)
        for key, modality, tier, ram, ttl in entries
    ])


@pytest.fixture
def mock():
    return MockAdapter()


@pytest.fixture
def registry(mock):
    registry = AdapterRegistry()
    registry.register(mock)
    return registry


@pytest.fixture
def storage(config, tmp_path, monkeypatch):
    cfg = config.storage
    cfg.external_root = tmp_path
    cfg.models_root = tmp_path / "models"
    cfg.caches_root = tmp_path / "caches"
    cfg.outputs_root = tmp_path / "outputs"
    cfg.min_free_gb = 0
    cfg.models_root.mkdir()
    monkeypatch.setattr("tarmac.core.volume.os.path.ismount", lambda path: path == tmp_path)
    return cfg


@pytest.fixture
def transport(monkeypatch):
    constructor = httpx.AsyncClient

    def install(handler):
        calls = []

        async def record(req):
            calls.append(req)
            return await handler(req)

        def client(**kwargs):
            assert kwargs.pop("trust_env") is False
            return constructor(trust_env=False, transport=httpx.MockTransport(record), **kwargs)

        monkeypatch.setattr(httpx, "AsyncClient", client)
        return calls

    return install


@pytest.fixture
def spawned(monkeypatch):
    actual_spawn = asyncio.create_subprocess_exec
    children = []

    async def spawn(*args, env, **options):
        assert env["HF_HUB_OFFLINE"] == "1"
        assert Path(env["TMPDIR"]).is_dir()
        process = await actual_spawn(sys.executable, "-c", "import time; time.sleep(60)", env=env, **options)
        children.append((args, env, process))
        return process

    monkeypatch.setattr(asyncio, "create_subprocess_exec", spawn)
    return children
