import asyncio
import json
from dataclasses import asdict
from unittest.mock import AsyncMock, Mock

import httpx
import pytest

from tarmac.adapters._chat import ChatAdapter, ChatServer
from tarmac.adapters.registry import AdapterRegistry
from tarmac.core import external
from tarmac.core.external import ExternalServiceStatus, probe_external_engines
from tarmac.core.process_probe import ProcessSnapshot
from tarmac.core.scheduler import MemoryBudgetError, MemoryLeaseScheduler
from tarmac.gateway.app import create_app
from tarmac.models import ProcessStatus


@pytest.fixture
def local_ports(monkeypatch):
    listened = []

    def install(ports, *, refused=()):
        monkeypatch.setattr(external, "LEGACY_PORTS", ports)
        snapshot = ProcessSnapshot({port: ProcessStatus(name, port, name, name) for port, name in ports.items()
                                    if port not in refused}, [])
        monkeypatch.setattr(external, "process_snapshot", lambda ports: snapshot)

        async def tcp(host, port):
            assert host == "127.0.0.1"
            listened.append(port)
            if port in refused:
                raise ConnectionRefusedError
            return None, Mock(close=Mock(), wait_closed=AsyncMock())

        monkeypatch.setattr(external.asyncio, "open_connection", tcp)
        return listened

    return install


async def test_external_residency_and_auth_without_secrets(local_ports, transport):
    ports = {8000: "Splash", 8080: "PolyStrata", 18084: "Strata", 18765: "oMLX",
             18083: "llama-server", 3425: "magpie", 18766: "pi-local-switch"}
    tcp_calls = local_ports(ports, refused={18766})
    secret = "sk-test-FORBIDDEN"

    async def upstream(request):
        assert "authorization" not in request.headers
        assert request.method == "GET" and request.url.host == "127.0.0.1"
        port, path = request.url.port, request.url.path
        if port == 8000:
            return httpx.Response(401, json={"error": secret})
        if port == 8080:
            return httpx.Response(200, json={
                "data": [
                    {"id": "org/qwen:4b", "status": {"value": "loaded"}, "api_key": secret},
                    {"id": secret},
                    {"id": "https://user:pass@127.0.0.1/model"},
                    {"id": "/Users/example/private/model"},
                    {"id": "x" * 48},
                ],
            })
        if port == 18084:
            return httpx.Response(200, json={"data": [{"id": "strata-model", "status": {"value": "unloaded"}}]})
        if port == 18765:
            assert path == "/api/status"
            return httpx.Response(200, json={"loaded_models": ["qwen-mlx"], "models_loaded": 1, "token": secret})
        if port == 3425 and path == "/v1/models":
            return httpx.Response(200, json={"data": [{"id": "remote-model"}]})
        return httpx.Response(404)

    calls = transport(upstream)
    results = await probe_external_engines(managed_ports={18083})
    assert set(tcp_calls) == set(ports) - {18083}
    assert 18083 not in {r.url.port for r in calls}
    for item in results:
        if item.listening:
            assert item.pid == item.port and item.process_name == item.cmdline_summary == item.name
            item.pid = item.process_name = item.cmdline_summary = None
    assert results == [
        ExternalServiceStatus("Splash", 8000, True, "auth_required", auth_required=True, category="cooperative"),
        ExternalServiceStatus("PolyStrata", 8080, True, "loaded", ["org/qwen:4b"], loaded_models=["org/qwen:4b"]),
        ExternalServiceStatus("Strata", 18084, True, "idle", ["strata-model"], category="cooperative"),
        ExternalServiceStatus("oMLX", 18765, True, "loaded", ["qwen-mlx"], loaded_models=["qwen-mlx"]),
        ExternalServiceStatus("magpie", 3425, True, "unknown", ["remote-model"], category="cooperative"),
        ExternalServiceStatus("pi-local-switch", 18766),
    ]
    assert secret not in json.dumps([asdict(item) for item in results])
    assert [req.url.path for req in calls if req.url.port == 8000] == ["/v1/models"]


async def test_external_timeouts_run_in_parallel(local_ports, transport, monkeypatch):
    local_ports({8000: "Splash", 8080: "PolyStrata", 18765: "oMLX"})
    monkeypatch.setattr(external, "PROBE_TIMEOUT", 0.04)
    both_started = asyncio.Event()
    slow_ports = set()

    async def upstream(request):
        if request.url.port == 18765:
            return httpx.Response(200, json={"models_loaded": 0, "loaded_models": []})
        slow_ports.add(request.url.port)
        if len(slow_ports) == 2:
            both_started.set()
        await asyncio.Event().wait()

    transport(upstream)
    async with asyncio.timeout(1):
        probes = asyncio.create_task(probe_external_engines())
        await both_started.wait()
        results = await probes
    for item in results:
        if item.listening:
            assert item.pid == item.port and item.process_name == item.cmdline_summary == item.name
            item.pid = item.process_name = item.cmdline_summary = None
    assert results == [
        ExternalServiceStatus("Splash", 8000, True, category="cooperative"),
        ExternalServiceStatus("PolyStrata", 8080, True),
        ExternalServiceStatus("oMLX", 18765, True, "idle"),
    ]


async def test_external_probe_bounds_and_ignores_invalid_http_payloads(local_ports, transport):
    local_ports({8000: "Splash", 8080: "PolyStrata", 18083: "llama-server"})

    async def upstream(request):
        if request.url.port == 8000:
            return httpx.Response(200, content=b"x" * (external.MAX_RESPONSE_BYTES + 1))
        if request.url.port == 8080:
            return httpx.Response(200, text="<html>shared proxy</html>")
        if request.url.path == "/api/status":
            return httpx.Response(200, json={"models": [{"id": "local.gguf", "loaded": True}]})
        return httpx.Response(404)

    transport(upstream)
    services = await probe_external_engines()
    assert [service.residency for service in services] == ["unknown", "unknown", "loaded"]
    assert services[2].models == ["local.gguf"]


async def test_scheduler_excludes_attached_ports_in_status_and_leases(config, catalog, guard, memory, monkeypatch, caplog):
    class AttachedAdapter(ChatAdapter):
        name = "mock"

        async def start(self, model):
            self._servers[model.id] = ChatServer("http://127.0.0.1:18765", model.id)

    registry = AdapterRegistry()
    registry.register(AttachedAdapter(config.storage))
    probe = AsyncMock(return_value=[
        ExternalServiceStatus("oMLX", 18765, True, "loaded", ["tracked"]),
        ExternalServiceStatus("PolyStrata", 8080, True, "loaded", ["polystrata"]),
        ExternalServiceStatus("Splash", 8000),
    ])
    monkeypatch.setattr("tarmac.core.scheduler.probe_external_engines", probe)
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    async with app.router.lifespan_context(app), httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    ) as client:
        assert (await client.post("/api/models/warm-a/load")).is_success
        assert probe.await_args.kwargs["managed_ports"] == set()
        first_count = probe.await_count
        caplog.clear()
        assert (await client.post("/api/models/warm-a/load")).is_success
        assert not caplog.text and probe.await_count == first_count
        status = (await client.get("/api/status")).json()
        assert probe.await_args.kwargs["managed_ports"] == {18765}
        assert status["external_services"] == [asdict(ExternalServiceStatus(
            "PolyStrata", 8080, True, "loaded", ["polystrata"],
        ))]
        assert (await client.post("/api/models/warm-a/unload")).json()["unloaded"]
        assert not app.state.scheduler.active_http_ports()


async def test_external_observation_does_not_replace_live_admission(
    config, catalog, registry, guard, memory, monkeypatch, caplog,
):
    probe = AsyncMock(return_value=[ExternalServiceStatus("Strata", 18084, True, "loaded", ["strata"])])
    monkeypatch.setattr("tarmac.core.scheduler.probe_external_engines", probe)
    scheduler = MemoryLeaseScheduler(config.memory, catalog, registry, guard, lambda: memory)
    async with scheduler.lease("micro"):
        probe.assert_not_awaited()
    async with scheduler.lease("exclusive"):
        assert "Strata :18084" in caplog.text
    memory.pressure_level = "critical"
    with pytest.raises(MemoryBudgetError, match="pressure=critical"):
        await scheduler.acquire("warm-a")
