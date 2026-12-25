import asyncio
import base64
import hashlib
import json
import re
import shutil
import subprocess
from dataclasses import asdict
from unittest.mock import AsyncMock

import httpx
import pytest

from tarmac.core.external import ExternalServiceStatus
from tarmac.gateway.app import create_app
from tarmac.gateway.dashboard import PAGE


def test_dashboard_language_switcher():
    html = PAGE.read_text(encoding="utf-8")
    assert '<button id="lang"' in html
    assert 'localStorage.getItem("tarmac-lang")' in html
    assert 'localStorage.setItem("tarmac-lang", lang)' in html
    assert 'zh: {' in html and 'en: {' in html


def test_dashboard_external_banner_and_pi_status_are_localized():
    html = PAGE.read_text(encoding="utf-8")
    assert 'id="external-warning" aria-labelledby="external-title" hidden' in html
    assert 'id="guide-pi-status" data-i18n="piChecking"' in html
    assert 'request("/api/connect")' in html
    assert "innerHTML" not in html
    assert 'write("external-services"' in html
    translated = [
        ("externalTitle", "检测到独立运行的本地 AI 服务", "Local AI services outside Tarmac"),
        ("externalLoaded", "模型已驻留", "Model loaded"),
        ("externalIdle", "未驻留模型", "No model loaded"),
        ("externalUnknown", "驻留状态未知", "Residency unknown"),
        ("externalAuth", "监听中，需认证", "Listening, authentication required"),
        ("piStatus", "Pi MCP：{0} · 模型提供方：{1}", "Pi MCP: {0} · Model provider: {1}"),
        ("piConfigured", "已配置", "Configured"),
        ("piUnconfigured", "未配置", "Unconfigured"),
    ]
    for key, zh, en in translated:
        assert f'"{key}": "{zh}"' in html and f'"{key}": "{en}"' in html


def test_dashboard_javascript_syntax():
    node = shutil.which("node")
    if node is None:
        pytest.skip("Node.js is required to check dashboard JavaScript syntax")
    script = PAGE.read_text(encoding="utf-8").split("<script>", 1)[1].split("</script>", 1)[0]
    subprocess.run([node, "--check", "-"], input=script, text=True, check=True)


def test_dashboard_upgrade_controls_and_aviation_markup():
    html = PAGE.read_text(encoding="utf-8")
    for hook in (
        'id="runway-aircraft"', 'class="runway-threshold"', 'id="legacy-services"',
        'id="upgrade-history"', 'document.createElementNS', 'prefers-reduced-motion',
        'plan.safe_auto_apply', 'dry_run: false', '/api/engines/upgrades/apply',
        '/api/engines/upgrades/history', 'BAY-', 'confirmUpgrade', 'cancelUpgrade',
    ):
        assert hook in html
    assert "window.confirm" not in html and "innerHTML" not in html
    for label in ("一键升级", "Upgrade", "跑道空闲 · 随时可起飞", "Runway clear · Ready for takeoff"):
        assert label in html
    zh = html.split("  zh: {", 1)[1].split("  en: {", 1)[0]
    en = html.split("  en: {", 1)[1].split("const byId", 1)[0]
    assert set(re.findall(r'^    "([^"]+)":', zh, re.MULTILINE)) == set(re.findall(r'^    "([^"]+)":', en, re.MULTILINE))
    assert set(re.findall(r'data-icon="(\w+)"', html)) == {"vault", "hangar", "radar", "takeoff", "wrench", "sliders"}


def test_dashboard_inline_upgrade_confirmation_only_applies_after_second_click():
    node = shutil.which("node")
    if node is None:
        pytest.skip("Node.js is required to exercise dashboard upgrade confirmation")
    page = PAGE.read_text(encoding="utf-8")
    controls = page.split("function upgradeControls", 1)[1].split("function renderDoctor", 1)[0]
    apply = page.split("async function applyEngineUpgrade", 1)[1].split('byId("check-remote").onclick', 1)[0]
    script = """
import assert from "node:assert/strict";
const node = (tag, text) => ({
  tag, text, children: [], append(...children) { this.children.push(...children); },
  setAttribute() {}, focus() {},
});
const remote = {disabled: false};
const byId = id => id === "check-remote" ? remote : null;
const t = key => key;
let confirmingUpgrade = null;
let upgradingEngine = null;
let doctorRemote = true;
const upgradeResults = new Map();
let posted;
let finish;
let refreshed;
const request = (...args) => {
  posted = args;
  return new Promise(resolve => { finish = resolve; });
};
function renderDoctor() {}
async function loadDoctor(remote) { refreshed = remote; }
function upgradeControls""" + controls + "async function applyEngineUpgrade" + apply + """
const engine = "splash";
const plan = {engine, safe_auto_apply: true};
const controls = () => upgradeControls(plan).children;
assert.equal(controls()[0].text, "oneClickUpgrade");
controls()[0].onclick();
assert.equal(posted, undefined);
assert.deepEqual(controls().map(button => button.text), ["confirmUpgrade", "cancelUpgrade"]);
controls()[1].onclick();
assert.equal(posted, undefined);
assert.equal(controls()[0].text, "oneClickUpgrade");
controls()[0].onclick();
const upgrading = controls()[0].onclick();
assert.deepEqual(posted, ["/api/engines/upgrades/apply?check_remote=true", {engine, dry_run: false}]);
assert.equal(controls()[0].text, "upgrading");
assert.equal(controls()[0].disabled, true);
finish({json: async () => ({outcome: "applied", previous_version: "1.7.0", installed_version: "1.7.3"})});
await upgrading;
assert.equal(upgradeResults.get(engine).outcome, "applied");
assert.equal(refreshed, true);
assert.equal(remote.disabled, false);
assert.equal(upgradeControls({engine, safe_auto_apply: false, availability: "check_remote"}).children[0].text,
             "check_remote");
"""
    subprocess.run([node, "--input-type=module", "-"], input=script, text=True, check=True)


async def test_dashboard_and_engine_routes(config, catalog, registry, guard, memory, storage):
    app = create_app(config, catalog, registry, lambda: memory, guard)
    async with app.router.lifespan_context(app), httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://127.0.0.1:19000", trust_env=False,
    ) as client:
        for path in ("/", "/dashboard"):
            page = await client.get(path)
            assert page.status_code == 200 and page.headers["content-type"].startswith("text/html")
            assert "Flight Queue" in page.text and "Check Remote Releases" in page.text
            assert "new EventSource" in page.text and "cdn" not in page.text and "innerHTML" not in page.text
            assert "30 秒上手 Tarmac" in page.text and "使用指南" in page.text
            assert "我知道了，下次收起" in page.text and "tarmac-guide-dismissed" in page.text
            assert page.text.count("class=\"subtitle\"") == 7
            assert 'aria-controls="parameters"' in page.text and 'id="parameter-table"' in page.text
            for key, value in {
                "guide-api": "http://127.0.0.1:19000/v1",
                "guide-mcp": "~/.local/bin/tarmac-mcp",
                "guide-open": "tarmac open",
            }.items():
                assert f'<code id="{key}">{value}</code>' in page.text and f'data-copy="{key}"' in page.text
            assert "navigator.clipboard" in page.text and 'document.execCommand("copy")' in page.text
            csp = page.headers["content-security-policy"]
            assert "frame-ancestors 'none'" in csp and "default-src 'none'" in csp and "unsafe-inline" not in csp
            assert "img-src 'self' blob:" in csp and "media-src 'self' blob:" in csp
            for hook in ('id="flight-outputs"', 'id="open-outputs"', "打开文件夹",
                         "/api/outputs/reveal", "/api/outputs/file?path=", "x-tarmac-output-path"):
                assert hook in page.text
            for tag in ("script", "style"):
                content = page.text.split(f"<{tag}>", 1)[1].split(f"</{tag}>", 1)[0]
                digest = base64.b64encode(hashlib.sha256(content.encode()).digest()).decode()
                assert f"{tag}-src 'sha256-{digest}'" in csp

        report = await client.get("/api/engines/doctor")
        assert report.status_code == 200 and len(report.json()["engines"]) == 10
        assert "engine_config" not in report.text
        listed = await client.get("/api/engines/upgrades")
        assert listed.status_code == 200 and len(listed.json()["plans"]) == 10
        response = await client.get("/api/engines/upgrades", params={"engine": "strata"})
        plan, = response.json()["plans"]
        assert plan["strategy"] == "app_manual"
        disabled = await client.post("/api/engines/upgrades/apply", json={"engine": "strata"})
        assert disabled.status_code == 200 and disabled.json() == plan
        assert not config.database.path.with_name("upgrade-history.json").exists()
        assert (await client.get("/api/engines/upgrades", params={"engine": "unknown"})).status_code == 404

        for headers in ({"Origin": "http://example.test"}, {"Host": "example.test"}, {"Sec-Fetch-Site": "cross-site"}):
            response = await client.post("/api/engines/upgrades/apply", headers=headers, json={
                "engine": "strata", "dry_run": False,
            })
            assert response.status_code == 403
        refusal = await client.post("/api/engines/upgrades/apply", json={"engine": "strata", "dry_run": False})
        assert refusal.status_code == 409 and "official DMG" in refusal.json()["detail"]


async def test_sse_keeps_only_safe_status_and_jobs_and_disconnects(config, catalog, registry, guard, memory, monkeypatch):
    secret = "TOP_SECRET_VALUE"
    catalog.models[2].engine_config["token"] = secret
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False, events_interval=0.01)
    monkeypatch.setattr("tarmac.core.scheduler.probe_external_engines", AsyncMock(return_value=[
        ExternalServiceStatus("PolyStrata", 8080, True, "loaded", ["test-model"]),
        ExternalServiceStatus("Splash", 8000),
    ]))
    jobs = app.state.jobs
    scope = {
        "type": "http", "asgi": {"version": "3.0", "spec_version": "2.3"}, "http_version": "1.1",
        "method": "GET", "scheme": "http", "server": ("127.0.0.1", 19000), "client": ("127.0.0.1", 5555),
        "path": "/api/events", "root_path": "", "headers": [], "query_string": b"",
    }
    finished = asyncio.Event()
    rendered = []
    includes_output = config.storage.outputs_root / "videos/example.mp4"

    async def send(message):
        if message["type"] == "http.response.start":
            assert message["status"] == 200 and b"text/event-stream" in dict(message["headers"])[b"content-type"]
        if message.get("body"):
            rendered.append(message["body"].decode())
            if len(rendered) == 2:
                finished.set()

    async def receive():
        await finished.wait()
        return {"type": "http.disconnect"}

    polls = 0
    list_jobs = jobs.list_jobs

    async def count_polls(*args, **kwargs):
        nonlocal polls
        polls += 1
        return await list_jobs(*args, **kwargs)

    monkeypatch.setattr(jobs, "list_jobs", count_polls)
    async with app.router.lifespan_context(app):
        pending = await jobs.submit("video", "video", {"authorization": secret})
        bad = await jobs.submit("video", "video", {"prompt": secret})
        done = await jobs.submit("video", "video", {})
        for job in (pending, bad, done):
            assert (await jobs.claim_next()).id == job.id
        await jobs.update_progress(pending.id, 0.25, secret)
        await jobs.fail(bad.id, f"Authorization: Bearer {secret}")
        await jobs.complete(done.id, {"path": str(includes_output), "token": secret})
        async with app.state.scheduler.lease("warm-a"):
            async with asyncio.timeout(2):
                await app(scope, receive, send)
            assert polls == 2
            assert len(rendered) == 2
            assert all(frame.startswith("event: status\ndata: ") and frame.endswith("\n\n") for frame in rendered)
            assert all(secret not in frame and "engine_config" not in frame for frame in rendered)
            payload = json.loads(rendered[-1].splitlines()[1].removeprefix("data: "))
            assert payload["status"]["scheduler"]["loaded_slots"][0]["model"] == {"id": "warm-a"}
            assert payload["status"]["memory"]["total_gb"] == 64
            assert payload["status"]["external_services"] == [asdict(ExternalServiceStatus(
                "PolyStrata", 8080, True, "loaded", ["test-model"],
            ))]
            mapped = {job["id"]: job for job in payload["jobs"]}
            assert mapped[done.id]["output_paths"] == [str(includes_output)]
            assert mapped[pending.id]["progress"] == 0.25 and mapped[pending.id]["phase"] == "running"
            assert mapped[bad.id]["error"] == "Engine job failed"


@pytest.fixture
def output_client(config, catalog, registry, guard, memory, storage):
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    return httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://localhost:19000", trust_env=False,
    )


async def test_reveal_output(output_client, storage, guard, monkeypatch):
    root = storage.outputs_root
    image = root / "生成 图.png"
    outside = root.parent / "outside.png"
    outside.write_bytes(b"outside")
    open_finder = AsyncMock()
    open_finder.return_value.wait = AsyncMock(return_value=0)
    monkeypatch.setattr("tarmac.gateway.dashboard.asyncio.create_subprocess_exec", open_finder)
    async with output_client as client:
        assert (await client.post("/api/outputs/reveal", json={})).status_code == 404
        assert not root.exists()
        root.mkdir()
        image.touch()
        link = root / "link.png"
        link.symlink_to(outside)

        for path, args in (
            (str(image), ("-R", str(image.resolve()))),
            (None, (str(root.resolve()),)),
            ("", (str(root.resolve()),)),
        ):
            response = await client.post("/api/outputs/reveal", json={"path": path}, headers={
                "Origin": "http://localhost:19000", "Sec-Fetch-Site": "same-origin",
            })
            assert response.status_code == 200
            assert response.json() == {"ok": True, "path": args[-1]}
            assert open_finder.await_args.args == ("/usr/bin/open", *args)
        assert (await client.post("/api/outputs/reveal", json={})).status_code == 200

        for path in (outside, link, root / "../outside.png", root / "../outputs/生成 图.png", image.name):
            assert (await client.post("/api/outputs/reveal", json={"path": str(path)})).status_code == 403
        assert (await client.post("/api/outputs/reveal", json={"path": str(root / "missing")})).status_code == 404
        for headers in (
            {"Origin": "http://example.test"}, {"Origin": "null"}, {"Origin": "http://localhost:19001"},
            {"Origin": "https://localhost:19000"}, {"Origin": "http://127.0.0.1:19000"},
            {"Sec-Fetch-Site": "cross-site"}, {"Host": "example.test"},
        ):
            assert (await client.post("/api/outputs/reveal", json={}, headers=headers)).status_code == 403
        guard.mounted = False
        assert (await client.post("/api/outputs/reveal", json={})).status_code == 503
        assert open_finder.await_count == 4
        guard.mounted = True
        open_finder.return_value.wait.return_value = 1
        response = await client.post("/api/outputs/reveal", json={})
        assert response.status_code == 502 and "open exited with 1" in response.json()["detail"]


async def test_output_media(output_client, storage, guard):
    root = storage.outputs_root
    root.mkdir()
    outside = root.parent / "outside.png"
    outside.touch()
    link = root / "link.png"
    link.symlink_to(outside)
    directory = root / "directory.png"
    directory.mkdir()
    async with output_client as client:
        for suffix, mime in (("PNG", "image/png"), ("mp4", "video/mp4"), ("wav", "audio/wav")):
            path = root / f"测试 #.{suffix}"
            path.write_bytes(b"test media")
            response = await client.get("/api/outputs/file", params={"path": str(path)})
            assert response.status_code == 200 and response.content == b"test media"
            assert response.headers["content-type"] == mime
            assert response.headers["x-content-type-options"] == "nosniff"
            assert response.headers["cache-control"] == "no-store"
            partial = await client.get("/api/outputs/file", params={"path": str(path)}, headers={"Range": "bytes=0-3"})
            assert partial.status_code == 206 and partial.content == b"test"

        for suffix in ("txt", "json"):
            (root / f"report.{suffix}").touch()
        for path in (outside, link, directory, root / "../outputs/测试 #.PNG", root / "report.txt", root / "report.json"):
            assert (await client.get("/api/outputs/file", params={"path": str(path)})).status_code == 403
        assert (await client.get("/api/outputs/file", params={"path": str(root / "missing.png")})).status_code == 404
        guard.mounted = False
        assert (await client.get("/api/outputs/file", params={"path": str(path)})).status_code == 503


def test_uvicorn_uses_bounded_graceful_shutdown(config, catalog, monkeypatch):
    from tarmac import cli
    from tarmac.gateway import app as gateway_app

    calls = []

    def fake_run(_app, **kwargs):
        calls.append(kwargs)

    monkeypatch.setattr(gateway_app, "load_tarmac_config", lambda: config)
    monkeypatch.setattr(gateway_app, "load_model_catalog", lambda: catalog)
    monkeypatch.setattr(gateway_app.uvicorn, "run", fake_run)
    monkeypatch.setattr(cli, "load_tarmac_config", lambda: config)
    monkeypatch.setattr(cli, "load_model_catalog", lambda: catalog)
    monkeypatch.setattr(cli.uvicorn, "run", fake_run)

    gateway_app.main()
    cli.up(mock=True)
    assert len(calls) == 2
    for kwargs in calls:
        timeout = kwargs.get("timeout_graceful_shutdown")
        assert isinstance(timeout, (int, float)) and 0 < timeout <= 5
