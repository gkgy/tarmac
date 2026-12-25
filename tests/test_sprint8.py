import asyncio
import json
import os
import subprocess
import sys
from unittest.mock import AsyncMock, Mock

import httpx
import pytest

from tarmac.adapters import _local
from tarmac.adapters.splash import SplashAdapter
from tarmac.core import external
from tarmac.core.external import ExternalServiceStatus
from tarmac.core.jobs import JobQueue
from tarmac.core.scheduler import MemoryBudgetError, MemoryLeaseScheduler
from tarmac.gateway.app import create_app
from tarmac.models import ModelCatalog


async def test_warm_lease_skips_external_probe(config, catalog, registry, guard, memory, monkeypatch):
    scheduler = MemoryLeaseScheduler(config.memory, catalog, registry, guard, lambda: memory)
    probe = AsyncMock(return_value=[])
    monkeypatch.setattr(scheduler, "external_services", probe)
    async with scheduler.lease("warm-a"), scheduler.lease("warm-a"):
        assert probe.await_count == 1


async def test_singleflight_and_ttl(config, catalog, registry, guard, memory, monkeypatch):
    now = [10.]
    scheduler = MemoryLeaseScheduler(config.memory, catalog, registry, guard, lambda: memory, clock=lambda: now[0])

    async def scan(**kwargs):
        await asyncio.sleep(0.01)
        return []

    probe = AsyncMock(side_effect=scan)
    monkeypatch.setattr("tarmac.core.scheduler.probe_external_engines", probe)
    await asyncio.gather(*(scheduler.external_services() for _ in range(6)))
    now[0] += 2
    await scheduler.external_services()
    assert probe.await_count == 1
    now[0] += 1.1
    await scheduler.external_services()
    assert probe.await_count == 2


@pytest.mark.parametrize("loaded,allowed", [("remote", True), ("different", False)])
async def test_attach_admission(loaded, allowed, config, catalog, registry, guard, memory, monkeypatch):
    model = catalog.models[2].model_copy(update={"engine": "splash", "engine_config": {
        "base_url": "http://127.0.0.1:8000", "remote_model": "remote",
    }})
    adapter = SplashAdapter(config.storage)
    monkeypatch.setattr(adapter, "_ready", AsyncMock(return_value=True))
    registry.register(adapter)
    scheduler = MemoryLeaseScheduler(config.memory, ModelCatalog(models=[model]), registry, guard, lambda: memory)
    service = ExternalServiceStatus("Splash", 8000, True, "loaded", [loaded])
    service.loaded_models = [loaded]
    service.pid, service.footprint_gb = 777, 24
    monkeypatch.setattr(scheduler, "external_services", AsyncMock(return_value=[service]))
    memory.wired_gb = 53
    if allowed:
        async with scheduler.lease(model.id):
            assert scheduler.status()["allocated_gb"] == model.est_ram_gb
    else:
        with pytest.raises(MemoryBudgetError) as denied:
            await scheduler.acquire(model.id)
        assert denied.value.blockers[0] == {"name": "Splash", "pid": 777, "footprint_gb": 24}
        assert denied.value.guidance


async def test_foreign_listener_is_conflict(monkeypatch):
    async def answer(reader, writer):
        await reader.read(4096)
        writer.close()

    async with await asyncio.start_server(answer, "127.0.0.1", 0) as server:
        port = server.sockets[0].getsockname()[1]
        monkeypatch.setattr(external, "LEGACY_PORTS", {port: "Splash"})
        service, = await external.probe_external_engines()
        assert service.residency == "port_conflict"
        assert service.pid == os.getpid()
        assert service.process_name and service.cmdline_summary
        assert service.footprint_gb > 0


async def test_portless_cli_in_status(config, catalog, registry, guard, memory, tmp_path, monkeypatch):
    script = tmp_path / "h3metal"
    script.write_text("import time; time.sleep(60)")
    proc = await asyncio.create_subprocess_exec(sys.executable, str(script), "generate", start_new_session=True)
    try:
        app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
        async with app.router.lifespan_context(app), httpx.AsyncClient(
            transport=httpx.ASGITransport(app), base_url="http://127.0.0.1", trust_env=False,
        ) as client:
            state = (await client.get("/api/status")).json()
            entry = next(row for row in state["unmanaged_processes"] if row["pid"] == proc.pid)
            assert entry["name"] == "h3metal" and entry["footprint_gb"] > 0
    finally:
        proc.terminate()
        await proc.wait()


async def test_spawn_isolated_and_registered(storage, tmp_path, monkeypatch):
    adapter = SplashAdapter(storage)
    registry = tmp_path / "runtime"
    monkeypatch.setenv("TARMAC_RUNTIME_DIR", str(registry))
    proc = await adapter.spawn([sys.executable, "-c", "import time; time.sleep(60)"])
    try:
        assert os.getpgid(proc.pid) == proc.pid
        record, = json.loads((registry / "managed-slots.json").read_text())
        assert record["pgid"] == record["pid"] == proc.pid
        assert record["lstart"] and record["command"]
    finally:
        await _local.terminate(proc)


def test_port_reservation_across_interpreters():
    with _local.reserve_managed_port() as port:
        result = subprocess.check_output([sys.executable, "-c",
            ("from tarmac.adapters._local import reserve_managed_port\n"
            "with reserve_managed_port() as port: print(port)")], text=True)
        assert int(result) != port


async def test_recover_abandoned_job(tmp_path):
    queue = JobQueue(tmp_path / "jobs.sqlite")
    await queue.init()
    job = await queue.submit("test", "llm", {})
    queued = await queue.submit("next", "llm", {})
    await asyncio.to_thread(subprocess.run, [sys.executable, "-c",
                    ("import asyncio,sys; from tarmac.core.jobs import JobQueue; "
                    "asyncio.run(JobQueue(sys.argv[1]).claim_next())"), str(queue.path)], check=True)
    await JobQueue(queue.path).init()
    recovered = await queue.get(job.id)
    assert recovered.status == "failed" and recovered.error == "daemon restarted while running"
    assert (await queue.get(queued.id)).status == "queued"


@pytest.mark.parametrize("enabled,confirm,expected", [(False, True, 403), (True, False, 400), (True, True, 200)])
async def test_reclaim_gates(enabled, confirm, expected, config, catalog, registry, guard, memory):
    config = config.model_copy(update={"external_coordination": enabled})
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    async with app.router.lifespan_context(app), httpx.AsyncClient(
        transport=httpx.ASGITransport(app), base_url="http://127.0.0.1", trust_env=False,
    ) as client:
        result = await client.post("/api/memory/reclaim-external", json={"confirm": confirm})
        assert result.status_code == expected
        if expected == 200:
            assert result.json()["before"] == result.json()["after"]
            assert result.json()["actions"] == []


async def test_authenticated_splash_discovery(config, catalog, registry, guard, memory, tmp_path, monkeypatch):
    script = tmp_path / "splash-qwen/server-entry.py"
    script.parent.mkdir()
    script.write_text("""
from http.server import BaseHTTPRequestHandler, HTTPServer
class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        allowed = self.headers.get('Authorization') == 'Bearer fixture-only'
        self.send_response(200 if allowed else 401)
        self.end_headers()
        if allowed:
            self.wfile.write(b'{"data":[{"id":"remote","loaded":true}]}')
    def log_message(self, *args): pass
server = HTTPServer(('127.0.0.1', 0), Handler)
print(server.server_port, flush=True)
server.serve_forever()
""")
    proc = await asyncio.create_subprocess_exec(sys.executable, str(script), stdout=asyncio.subprocess.PIPE)
    try:
        port = int(await proc.stdout.readline())
        key = tmp_path / "key.json"
        key.write_text('{"auth":{"api_key":"fixture-only"}}')
        monkeypatch.setattr(external, "LEGACY_PORTS", {port: "Splash"})
        model = catalog.models[2].model_copy(update={"engine": "splash", "engine_config": {
            "base_url": f"http://127.0.0.1:{port}", "api_key_file": str(key),
        }})
        scheduler = MemoryLeaseScheduler(config.memory, ModelCatalog(models=[model]), registry, guard, lambda: memory)
        service, = await scheduler.external_services()
        assert service.residency == "loaded" and service.loaded_models == ["remote"]
        assert "fixture-only" not in repr(service)
    finally:
        proc.terminate()
        await proc.wait()


async def test_orphan_sweep_validates_command_and_owner(storage, tmp_path, monkeypatch):
    from tarmac.core import managed

    directory = tmp_path / "runtime"
    monkeypatch.setenv("TARMAC_RUNTIME_DIR", str(directory))
    adapter = SplashAdapter(storage)
    proc = await adapter.spawn([sys.executable, "-c", "import time; time.sleep(60)"])
    path = directory / "managed-slots.json"
    try:
        record, = json.loads(path.read_text())
        await managed.sweep_orphans()
        assert proc.returncode is None
        exited = await asyncio.create_subprocess_exec(sys.executable, "-c", "pass")
        await exited.wait()
        record["owner_pid"] = exited.pid
        for mismatch in ({"command": "different"}, {"lstart": "other startup"}, {"pgid": os.getpgrp()}):
            path.write_text(json.dumps([record | mismatch]))
            await managed.sweep_orphans()
            assert proc.returncode is None
        path.write_text(json.dumps([record]))
        await managed.sweep_orphans()
        assert await asyncio.wait_for(proc.wait(), 2) < 0
    finally:
        await _local.terminate(proc)


def test_tree_footprint_disjoint_and_fallback(monkeypatch):
    from tarmac.core import process_probe as probe
    from tarmac.core.memory import GIB

    rows = """
10 1 10 /bin/splash serve-native
11 10 10 /bin/worker
12 10 10 /bin/strata
20 1 20 /bin/h3metal generate
21 20 20 /bin/worker
22 20 20 /bin/llama-server
30 1 30 python -m mlx_lm.generate
31 1 31 python -m mlx_vlm.generate
32 1 32 python /opt/ComfyUI/main.py
33 1 33 python -c h3metal
40 1 40 python -m mlx_lm.generate
41 40 40 /bin/worker
"""
    calls = []

    def output(args, **kwargs):
        calls.append(args[0])
        if "lsof" in args[0]:
            return "p10\ncsplash\nn127.0.0.1:8000\np12\ncstrata\nn127.0.0.1:18084"
        if "top" in args[0]:
            return "21   1024M"
        return rows

    monkeypatch.setattr(probe, "_output", output)
    monkeypatch.setattr(probe, "_rusage", lambda: None)
    monkeypatch.setattr(probe, "footprint_bytes", lambda pid: None if pid == 21 else GIB)
    snapshot = probe.process_snapshot([8000, 18084], managed_groups={40})
    assert snapshot.owners[8000].footprint_gb == 2
    assert snapshot.owners[18084].footprint_gb == 1
    assert [(p.name, p.footprint_gb) for p in snapshot.unmanaged] == [
        ("h3metal", 3), ("mlx_lm", 1), ("mlx_vlm", 1), ("ComfyUI", 1),
    ]
    assert calls == ["/usr/sbin/lsof", "/bin/ps", "/usr/bin/top"]


@pytest.mark.parametrize("signal_error", [
    pytest.param(ProcessLookupError(), id="exited"),
    pytest.param(None, id="alive"),
    pytest.param(PermissionError(), id="alive-without-permission"),
])
def test_top_fallback_after_libproc_miss(monkeypatch, signal_error):
    from tarmac.core import process_probe as probe
    from tarmac.core.memory import GIB

    pid = 721
    monkeypatch.setattr(probe.sys, "platform", "darwin")
    monkeypatch.setattr(probe, "_output", lambda args: f"{pid} 1 {pid} /bin/h3metal generate")
    monkeypatch.setattr(probe, "_rusage", lambda: lambda *args: -1)
    check_alive = Mock(side_effect=signal_error)
    monkeypatch.setattr(os, "kill", check_alive)
    top = Mock(return_value={pid: GIB})
    monkeypatch.setattr(probe, "_top_footprints", top)

    process, = probe.process_snapshot({}).unmanaged

    if isinstance(signal_error, ProcessLookupError):
        top.assert_not_called()
        assert process.footprint_gb is None
    else:
        top.assert_called_once_with([pid])
        assert process.footprint_gb == 1
    check_alive.assert_called_once_with(pid, 0)


@pytest.mark.parametrize("managed,listener,expected", [(False, 123, 1), (True, 123, 0), (False, 456, 0)])
async def test_reclaim_omlx_verified_loaded_models_only(managed, listener, expected, transport, monkeypatch):
    from tarmac.core import reclaim

    service = ExternalServiceStatus("oMLX", 18765, True, "loaded", ["one", "two"],
                                    pid=123, loaded_models=["one"])
    if managed:
        service.residency = "port_conflict"
    monkeypatch.setattr(reclaim, "listeners", lambda ports: {18765: {listener}})

    async def upstream(request):
        assert request.url.path == "/v1/models/one/unload" and request.method == "POST"
        return httpx.Response(200)

    calls = transport(upstream)
    result = await reclaim.reclaim_services([service], {}, True)
    assert len(calls) == expected
    if result:
        assert result[0]["status"] == ("requested" if expected else "ownership_changed")


@pytest.mark.parametrize("allow,code,owner,stop", [
    (False, 404, 123, False), (True, 200, 123, False), (True, 409, 123, False),
    (True, 404, 456, False), (True, 404, 123, True),
])
async def test_launchctl_fallback(allow, code, owner, stop, transport, monkeypatch):
    from tarmac.core import reclaim

    service = ExternalServiceStatus("Splash", 8000, True, "loaded", pid=123)
    monkeypatch.setattr(reclaim, "listeners", lambda ports: {8000: {123}})
    launched = []

    def launch(args, **kwargs):
        launched.append(args)
        return subprocess.CompletedProcess(args, 0, f"  pid = {owner}\n")

    async def upstream(req):
        assert req.method == "POST" and req.url.path == "/v1/memory/release"
        return httpx.Response(code)

    calls = transport(upstream)
    monkeypatch.setattr(reclaim.subprocess, "run", launch)
    await reclaim.reclaim_services([service], {}, allow)
    assert len(calls) == 1
    assert [args for args in launched if args[1] == "stop"] == (
        [["/bin/launchctl", "stop", "local.splash.qwen-uncensored"]] if stop else []
    )
    assert all(args[1] in {"print", "stop"} for args in launched)


async def test_reclaim_cross_origin_rejected(config, catalog, registry, guard, memory, monkeypatch):
    config.external_coordination = True
    app = create_app(config, catalog, registry, lambda: memory, guard)
    reclaim = AsyncMock()
    monkeypatch.setattr(app.state.scheduler, "reclaim_external", reclaim)
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app), base_url="http://localhost",
                                 trust_env=False) as client:
        path = "/api/memory/reclaim-external"
        assert (await client.post(path, json={"confirm": True}, headers={"Origin": "https://example.org"})).status_code == 403
        assert (await client.post(path, json={"confirm": "true"})).status_code == 422
        assert (await client.post(path, json={"confirm": True, "allow_stop": True})).status_code == 403
    reclaim.assert_not_called()


def test_memory_bar_never_double_stacks_wired(memory):
    from tarmac.gateway.dashboard import memory_breakdown
    from tarmac.models import ProcessStatus

    memory.used_gb, memory.wired_gb = 41, 36
    slots = {"allocated_gb": 33}
    services = [ExternalServiceStatus("Splash", 8000, footprint_gb=25),
                ExternalServiceStatus("oMLX", 18765, residency="port_conflict", footprint_gb=8)]
    snapshot = memory_breakdown(memory, slots, services, [ProcessStatus("cli", 22, "cli", "cli", 4)])
    assert snapshot == {"external_gb": 29, "slots_gb": 12, "system_other_gb": 0}
    assert sum(snapshot.values()) == memory.used_gb


async def test_recovery_preserves_live_worker_claim(tmp_path):
    queue = JobQueue(tmp_path / "jobs.sqlite")
    await queue.init()
    await queue.submit("a", "llm", {})
    running = await queue.claim_next()
    await JobQueue(queue.path).init()
    assert (await queue.get(running.id)).status == "running"


async def test_terminate_kills_resistant_grandchild(storage):
    adapter = SplashAdapter(storage)
    child = "import signal,time; signal.signal(signal.SIGTERM, signal.SIG_IGN); print('ready', flush=True); time.sleep(60)"
    script = ("import os,sys,subprocess,time; "
              "kid=subprocess.Popen([sys.executable,'-c',sys.argv[1]]); "
              "print(kid.pid,os.environ['TARMAC_MANAGED_BY_PID'],os.environ['TARMAC_SLOT_MODEL'],flush=True); "
              "time.sleep(60)")
    process = await adapter.spawn([sys.executable, "-c", script, child], model_id="fixture-model",
                                  stdout=asyncio.subprocess.PIPE)
    try:
        pid, parent, model = (await process.stdout.readline()).decode().split()
        assert int(parent) == os.getpid() and model == "fixture-model"
        assert await process.stdout.readline() == b"ready\n"
        assert os.getpgid(int(pid)) == process.pid
    finally:
        await _local.terminate(process)
    async with asyncio.timeout(2):
        while True:
            try:
                os.kill(int(pid), 0)
            except ProcessLookupError:
                break
            await asyncio.sleep(0.05)


def test_dashboard_segments_fit_reported_used_memory():
    from tarmac.gateway.dashboard import PAGE

    source = PAGE.read_text().split("function renderStatus(", 1)[1].split('\n}', 1)[0]
    script = """
const nodes = {};
const end = Symbol();
function byId(key) {
  if (key === 'soft') throw end;
  return nodes[key] ||= {dataset:{},style:{}};
}
const t = key => key, units = String, write = () => {};
""" + "function renderStatus(" + source + """
}
try {
 renderStatus({memory:{total_gb:64,used_gb:41,wired_gb:36},volume:{},scheduler:{allocated_gb:33},
               memory_breakdown:{external_gb:29,slots_gb:12,system_other_gb:0}});
} catch (error) { if (error !== end) throw error; }
console.log(Object.values(nodes).reduce((n,v) => n + (parseFloat(v.style.width) || 0),0));
"""
    assert float(subprocess.check_output(["node", "-e", script], text=True)) == pytest.approx(100 * 41 / 64)


async def test_omlx_scoped_key_and_h3capp_token(tmp_path, transport, monkeypatch):
    from tarmac.core.process_probe import ProcessSnapshot
    from tarmac.models import ProcessStatus

    async def tcp(*args):
        from unittest.mock import Mock
        return None, Mock(close=Mock(), wait_closed=AsyncMock())

    monkeypatch.setattr(asyncio, "open_connection", tcp)
    key = tmp_path / "key"
    key.write_text("fixture-only")
    owners = {18765: ProcessStatus("oMLX", 11, "omlx", "omlx"), 8420: ProcessStatus("H3cApp", 12, "H3cApp", "H3cApp")}

    async def upstream(request):
        assert request.headers["Authorization"] == "Bearer fixture-only" and request.method == "GET"
        if request.url.port == 8420:
            return httpx.Response(200, json={"is_generating": True})
        if request.url.path == "/api/status":
            return httpx.Response(403)
        return httpx.Response(200, json={"data": [{"id": "fixture", "loaded": True}]})

    transport(upstream)
    async with httpx.AsyncClient(trust_env=False) as client:
        snapshot = ProcessSnapshot(owners, [])
        omlx, h3 = await asyncio.gather(*(external._probe_port(client, port, owner.name, snapshot, key)
                                         for port, owner in owners.items()))
    assert omlx.residency == h3.residency == "loaded"
    assert omlx.loaded_models == ["fixture"] and not omlx.auth_required
    assert "fixture-only" not in repr([omlx, h3])


@pytest.mark.parametrize("name,port,path,payload", [
    ("ComfyUI", 8188, "/free", {"unload_models": True, "free_memory": True}),
    ("H3cApp", 8420, "/api/cancel", {}),
])
async def test_soft_reclaim_routes(name, port, path, payload, transport, monkeypatch):
    from tarmac.core import reclaim

    service = ExternalServiceStatus(name, port, True, "loaded", pid=123)
    monkeypatch.setattr(reclaim, "listeners", lambda ports: {port: {123}})

    async def upstream(req):
        assert req.url.port == port and req.url.path == path and json.loads(req.content) == payload
        return httpx.Response(200)

    calls = transport(upstream)
    result = await reclaim.reclaim_services([service], {}, False)
    assert len(calls) == 1 and result[0]["status"] == "requested"


async def test_unverified_listener_never_reaches_attach(config, catalog, registry, guard, memory, monkeypatch):
    from tarmac.core.scheduler import AdapterOperationError

    model = catalog.models[2].model_copy(update={"engine": "splash", "engine_config": {"managed": False}})
    adapter = SplashAdapter(config.storage)
    start = AsyncMock()
    monkeypatch.setattr(adapter, "start", start)
    registry.register(adapter)
    scheduler = MemoryLeaseScheduler(config.memory, ModelCatalog(models=[model]), registry, guard, lambda: memory)
    monkeypatch.setattr(scheduler, "external_services", AsyncMock(return_value=[
        ExternalServiceStatus("Splash", 8000, listening=True),
    ]))
    with pytest.raises(AdapterOperationError, match="cannot verify listener on port 8000"):
        await scheduler.acquire(model.id)
    start.assert_not_awaited()
