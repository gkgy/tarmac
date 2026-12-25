import asyncio
import hashlib
import json
import os
import plistlib
import subprocess
import sys
import tarfile
from contextlib import asynccontextmanager
from io import BytesIO
from pathlib import Path
from types import SimpleNamespace
from zipfile import ZipFile, ZipInfo

import httpx
import pytest
from typer.testing import CliRunner

from tarmac import cli
from tarmac.adapters.llama_cpp import default_executable
from tarmac.core import splash_upgrade, upgrades
from tarmac.core.scheduler import MemoryLeaseScheduler, ModelBusyError
from tarmac.gateway.app import create_app
from tarmac.models import ModelCatalog, ModelSpec

EMPTY = ModelCatalog(models=[])


async def test_doctor_deduplicates_legacy_service_notes(config, tmp_path, monkeypatch):
    def entry(target, *notes):
        return SimpleNamespace(target=target, notes=list(notes))

    monkeypatch.setattr(upgrades, "plan_migration", lambda *_: [
        entry("strata (catalog entry needs verification)", "Verify the listener."),
        entry("strata (catalog entry needs verification)", "Verify the listener."),
        entry("strata (catalog entry needs verification)", "Verify the listener.", "Port 8080 is shared."),
        entry("splash", "Check concurrent memory use."),
    ])
    report = await upgrades.run_doctor(config, EMPTY, home=tmp_path)
    assert report.legacy_warnings == [
        "strata (catalog entry needs verification): Verify the listener. Port 8080 is shared.",
        "splash: Check concurrent memory use.",
    ]


async def test_upgrade_history_route(config, registry):
    app = create_app(config, EMPTY, registry)
    path = config.database.path.with_name("upgrade-history.json")
    row = {
        "engine": "llama_cpp", "strategy": "symlink_switch",
        "started_at": "2026-11-25T12:00:00Z", "finished_at": "2026-11-25T12:00:01Z",
        "previous_version": "b100", "installed_version": "b110", "outcome": "applied",
        "rollback_commands": ['ln -sfn llama-b100 "$HOME/.local/lib/llama-current"'],
    }
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://localhost") as client:
        assert (await client.get("/api/engines/upgrades/history")).json() == {"records": []}
        assert not path.exists()
        path.write_text(json.dumps([dict(row, secret="private"), dict(row, installed_version="b120")]))
        response = await client.get("/api/engines/upgrades/history")
        assert response.status_code == 200 and "no-store" in response.headers["cache-control"]
        assert response.json()["records"] == [dict(row, installed_version="b120"), row]
        path.write_text("corrupt private text")
        response = await client.get("/api/engines/upgrades/history")
        assert response.status_code == 409 and "private" not in response.text


@pytest.mark.parametrize(("engine", "output", "expected"), [
    ("llama_cpp", "version: 1.0.0-dev (build 12631, commit e300919cc)\nbuilt with AppleClang", "b12631"),
    ("llama_cpp", "build 22222", "b22222"),
    ("llama_cpp", "version: 4511 (abc123)", "b4511"),
    ("llama_cpp", "version: 1.0.0-dev", None),
    ("h3metal", "h3metal 0.6.4", "0.6.4"),
    ("omlx", "0.6.4", "0.6.4"),
    ("omlx", "error: module not found", None),
])
def test_parse_cli_version(engine, output, expected):
    assert upgrades.parse_cli_version(engine, output) == expected


def test_other_version_parsers():
    assert upgrades.parse_bundle_version(plistlib.dumps({"CFBundleShortVersionString": "0.9.0"})) == "0.9.0"
    assert upgrades.parse_bundle_version(b"not a plist") is None
    assert upgrades.parse_bundle_version(plistlib.dumps({"CFBundleShortVersionString": "secret/path"})) is None
    packages = {"mlx": "mlx", "torch": "torch"}
    assert upgrades.parse_package_versions('{"mlx":"0.3.1","torch":1,"api_key":"x"}', packages) == {"mlx": "0.3.1"}
    assert upgrades.parse_package_versions("bad json", packages) == {}
    revision, committed = upgrades.parse_git_version("88ab4a0", "2026-09-24")
    assert revision == "88ab4a0" and committed.isoformat() == "2026-09-24"
    assert upgrades.parse_git_version("bad sha", "bad date") == (None, None)
    assert upgrades.parse_remote_version({"tag_name": "b12631"}, "tag_name") == "b12631"
    assert upgrades.parse_remote_version([{"name": "v1.2.3"}], "tags") == "v1.2.3"
    assert upgrades.parse_remote_version({"info": {"version": "1.0.0rc1"}}, "pypi") == "1.0.0rc1"
    assert upgrades.parse_remote_version({"tag_name": "secret/path"}, "tag_name") is None


def _binary(path, stdout):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(f"#!/bin/sh\nprintf '%s\\n' '{stdout}'\n", encoding="utf-8")
    path.chmod(0o755)


def _model(engine, path, **engine_config):
    return ModelSpec(
        id=engine, name=engine, engine=engine, modality="llm", path=path,
        est_ram_gb=39, tier="warm", engine_config=engine_config,
    )


@pytest.fixture
def llama(tmp_path, storage):
    home = tmp_path / "user"
    lib = home / ".local/lib"
    for build in (80, 100, 120):
        _binary(lib / f"llama-b{build}/llama-server", f"build {build}")
        (lib / f"llama-b{build}/padding").write_bytes(os.urandom(2 * 1024**2))
    (lib / "llama-b999").symlink_to(lib / "llama-b120", target_is_directory=True)
    link = lib / "llama-current"
    link.symlink_to("llama-b100")
    model = _model("llama_cpp", storage.models_root, executable=str(link / "llama-server"))
    return home, lib, link, ModelCatalog(models=[model])


async def test_doctor_inventory_and_residue(config, storage, llama):
    home, lib, _, catalog = llama
    splash = lib / "splash-current"
    for version in ("1.4.0", "1.7.0"):
        _binary(lib / f"splash-{version}/engine/splash", "binary")
        (lib / f"splash-{version}/padding").write_bytes(os.urandom(2 * 1024**2))
    splash.symlink_to("splash-1.7.0")
    state = storage.external_root / "AI/h3metal/state"
    checkpoint = state / "checkpoint"
    checkpoint.mkdir(parents=True)
    (checkpoint / "data").write_bytes(os.urandom(2 * 1024**2))
    (state / "model").mkdir()
    for filename in ("dit.h3m", "te.h3m", "vae.h3m"):
        (state / "model" / filename).touch()
    (state / "model/dit-pdmd.h3m").touch()
    agents = home / "Library/LaunchAgents"
    agents.mkdir(parents=True)
    token = "dangerous-secret"
    (agents / "local.inkling-2-mini.plist").write_bytes(plistlib.dumps({
        "Label": "local.inkling-2-mini",
        "ProgramArguments": ["llama-server", "--port", str(config.server.port), "--api-key", token],
    }))
    path = storage.models_root / token
    bad_model = _model("unknown", path, api_key=token).model_copy(update={"est_ram_gb": 51})
    sample = await upgrades.run_doctor(config, ModelCatalog(models=[*catalog.models, bad_model]), home=home)
    assert [item.engine for item in sample.engines] == list(upgrades.ENGINES)
    assert sample.volume.healthy and sample.caches_isolated
    engines = {item.engine: item for item in sample.engines}
    assert engines["llama_cpp"].version == "b100"
    assert [(row.name, row.older) for row in engines["llama_cpp"].siblings] == [
        ("llama-b120", False), ("llama-b80", True),
    ]
    assert engines["llama_cpp"].reclaimable_gib > 0
    assert engines["splash"].version == "1.7.0" and engines["splash"].reclaimable_gib > 0
    assert engines["h3metal"].reclaimable_gib > 0
    assert any("2–4 step" in line for line in engines["h3metal"].notes)
    assert any("tier budget" in note for note in sample.models[0].notes)
    assert not sample.models[1].path_exists
    assert any("conflicts" in warning for warning in sample.legacy_warnings)
    assert token not in sample.model_dump_json()


async def test_doctor_reports_cache_escape_and_remote_errors(config, storage, monkeypatch, tmp_path):
    config.storage.caches_root = tmp_path.parent / "cache-escape"
    constructor = httpx.AsyncClient
    calls = []

    def respond(request):
        calls.append(str(request.url))
        if request.url.path.endswith("/releases/latest"):
            return httpx.Response(200, json=_release("llama_cpp", "b12345", b"fixture"))
        raise httpx.ConnectError("credentialed proxy details", request=request)

    def client(**kwargs):
        assert kwargs["timeout"] == 5
        return constructor(transport=httpx.MockTransport(respond), **kwargs)

    monkeypatch.setattr(httpx, "AsyncClient", client)
    report = await upgrades.run_doctor(config, EMPTY, home=tmp_path / "user")
    assert not calls and not report.caches_isolated
    report = await upgrades.run_doctor(config, EMPTY, home=tmp_path / "user", check_remote=True)
    assert len(calls) == 6
    assert report.engines[0].remote_versions == {"llama_cpp": "b12345"}
    assert "remote_check_error: comfyui" in report.engines[6].notes
    assert "credentialed proxy" not in report.model_dump_json()


async def test_symlink_preview_and_apply(config, llama, tmp_path):
    home, lib, link, catalog = llama
    history = tmp_path / "history.json"
    plan = await upgrades.apply_upgrade("llama_cpp", config, catalog, home=home, history_path=history)
    assert plan.safe_auto_apply and plan.target_version == "b120"
    assert plan.strategy == "symlink_switch" and "llama-b100" in plan.rollback_commands[0]
    assert link.readlink() == Path("llama-b100") and not history.exists()

    record = await upgrades.apply_upgrade(
        "llama_cpp", config, catalog, dry_run=False, home=home, history_path=history,
    )
    assert link.resolve() == lib / "llama-b120"
    assert record.outcome == "applied" and record.installed_version == "b120"
    assert json.loads(history.read_text()) == [record.model_dump(mode="json")]
    assert (lib / "llama-b100/llama-server").is_file()
    assert not list(lib.glob(".tarmac-link-*"))


async def test_symlink_post_failure_restores_original_relative_target(config, llama, tmp_path, monkeypatch):
    home, lib, link, catalog = llama
    history = tmp_path / "history.json"
    _binary(lib / "llama-b120/llama-server", "build 120")
    verify = upgrades._version_after_switch

    def bad_version(engine, install):
        return None if install.path.resolve().name == "llama-b120" else verify(engine, install)

    monkeypatch.setattr(upgrades, "_version_after_switch", bad_version)
    with pytest.raises(upgrades.UpgradeError, match="Previous installation restored"):
        await upgrades.apply_upgrade("llama_cpp", config, catalog, dry_run=False, home=home, history_path=history)
    assert link.readlink() == Path("llama-b100")
    assert json.loads(history.read_text())[0]["outcome"] == "rolled_back"


async def test_splash_only_switches_complete_managed_builds(config, storage, tmp_path):
    home = tmp_path / "user"
    lib = home / ".local/lib"
    for tag in ("1.7.0", "1.8.0", "1.9.0"):
        root = lib / f"splash-{tag}"
        _binary(root / "engine/splash", tag)
        if tag != "1.9.0":
            _binary(root / "python/bin/python3", "fixture")
            server = root / "server/server.py"
            server.parent.mkdir()
            server.touch()
    link = lib / "splash-current"
    link.symlink_to("splash-1.7.0")
    attached = _model("splash", storage.models_root)
    managed = _model("splash", storage.models_root, managed=True)
    assert not (await upgrades.plan_upgrade("splash", config, ModelCatalog(models=[attached]), home=home)).safe_auto_apply
    record = await upgrades.apply_upgrade(
        "splash", config, ModelCatalog(models=[managed]), dry_run=False, home=home,
    )
    assert record.installed_version == "1.8.0"
    assert link.readlink() == Path("splash-1.8.0")


async def test_ssd_and_app_manual_refusal_are_non_mutating(config, llama, tmp_path, monkeypatch):
    home, _, link, catalog = llama
    history = tmp_path / "history.json"
    plan = await upgrades.plan_upgrade("h3capp", config, catalog, home=home)
    assert plan.strategy == "app_manual" and not plan.safe_auto_apply
    with pytest.raises(upgrades.UpgradeError, match="official DMG"):
        await upgrades.apply_upgrade("h3capp", config, catalog, dry_run=False, home=home, history_path=history)
    monkeypatch.setattr("tarmac.core.volume.os.path.ismount", lambda path: False)
    with pytest.raises(upgrades.VolumeUnavailableError):
        await upgrades.apply_upgrade("llama_cpp", config, catalog, dry_run=False, home=home, history_path=history)
    assert not history.exists() and link.readlink() == Path("llama-b100")


async def test_apply_refuses_history_inside_registered_weights(config, llama, tmp_path):
    home, _, link, catalog = llama
    weights = tmp_path / "custom-weights"
    weights.mkdir()
    catalog.models.append(_model("omlx", weights))
    history = weights / "upgrade-history.json"
    with pytest.raises(upgrades.UpgradeError, match="protected model"):
        await upgrades.apply_upgrade("llama_cpp", config, catalog, dry_run=False, home=home, history_path=history)
    assert not list(weights.iterdir())
    assert link.readlink() == Path("llama-b100")


def test_upgrade_cli_explicit_engine_and_confirmation(monkeypatch):
    plan = upgrades.UpgradePlan(
        engine="comfyui", current_version="aa12345", target_version="bb12345", strategy="git_pull",
        safe_auto_apply=True, requires_eviction=True, backup_note="fixture",
    )
    applied = []

    async def preview(*args, **kwargs):
        return [plan]

    def apply(engine, check_remote):
        applied.append((engine, check_remote))
        return {"outcome": "applied"}

    monkeypatch.setattr(cli, "plan_upgrades", preview)
    monkeypatch.setattr(cli, "_apply_cli", apply)
    runner = CliRunner()
    assert runner.invoke(cli.app, ["upgrade", "--apply", "--yes"]).exit_code != 0
    assert runner.invoke(cli.app, ["upgrade", "comfyui"]).exit_code == 0
    assert runner.invoke(cli.app, ["upgrade", "comfyui", "--apply"], input="n\n").exit_code != 0
    assert not applied
    assert runner.invoke(cli.app, ["upgrade", "comfyui", "--apply", "--yes", "--check-remote"]).exit_code == 0
    assert applied == [("comfyui", True)]


def _git(repo, *args):
    return subprocess.check_output(["git", "-C", str(repo), *args], text=True).strip()


async def test_git_ff_and_dirty_refusal(config, storage, tmp_path, monkeypatch):
    home = tmp_path / "user"
    remote = tmp_path / "upstream"
    remote.mkdir()
    _git(remote, "init", "-b", "main")
    _git(remote, "config", "user.email", "fixture@example.test")
    _git(remote, "config", "user.name", "Fixture")
    _git(remote, "config", "commit.gpgsign", "false")
    (remote / "main.py").write_text("before\n")
    _git(remote, "add", "main.py")
    _git(remote, "commit", "-m", "initial")
    clone = home / "AI/ComfyUI"
    clone.parent.mkdir(parents=True)
    _git(clone.parent, "clone", str(remote), str(clone))
    _binary(clone / ".venv/bin/python", "fixture")
    (clone / ".git/info/exclude").write_text(".venv/\nextra_model_paths.yaml\n")
    (clone / "extra_model_paths.yaml").touch()
    (remote / "main.py").write_text("after\n")
    _git(remote, "commit", "-am", "upstream")
    monkeypatch.setattr(upgrades, "_official_comfy_origin", lambda origin: origin == str(remote))
    catalog = ModelCatalog(models=[_model("comfyui", storage.models_root)])
    original = _git(clone, "rev-parse", "HEAD")
    pending = clone / "draft"
    pending.touch()
    plan = await upgrades.plan_upgrade("comfyui", config, catalog, home=home)
    assert not plan.safe_auto_apply
    with pytest.raises(upgrades.UpgradeError, match="clean"):
        await upgrades.apply_upgrade("comfyui", config, catalog, home=home, dry_run=False)
    assert _git(clone, "rev-parse", "HEAD") == original
    pending.unlink()
    plan = await upgrades.plan_upgrade("comfyui", config, catalog, home=home)
    assert plan.safe_auto_apply and plan.strategy == "git_pull"
    assert original.startswith(plan.rollback_commands[0].split()[-1])
    save_history = upgrades._save_history

    def fail_success_record(path, records):
        if records[-1].outcome == "applied":
            raise OSError("fixture history failure")
        save_history(path, records)

    with monkeypatch.context() as failure:
        failure.setattr(upgrades, "_save_history", fail_success_record)
        with pytest.raises(upgrades.UpgradeError, match="Previous installation restored"):
            await upgrades.apply_upgrade("comfyui", config, catalog, home=home, dry_run=False)
    assert _git(clone, "rev-parse", "HEAD") == original
    assert (clone / "main.py").read_text() == "before\n"
    record = await upgrades.apply_upgrade("comfyui", config, catalog, home=home, dry_run=False)
    assert record.previous_version == original and record.rollback_commands == plan.rollback_commands
    assert record.installed_version == _git(remote, "rev-parse", "HEAD")
    assert (clone / "main.py").read_text() == "after\n"

    # Git's normal fast-forward can overwrite ignored files.
    local_config = clone / "extra_model_paths.yaml"
    local_config.write_text("user model settings")
    (remote / local_config.name).write_text("upstream settings")
    _git(remote, "add", local_config.name)
    _git(remote, "commit", "-m", "add an upstream file that already exists locally")
    with pytest.raises(upgrades.UpgradeError, match="overwrite existing local files"):
        await upgrades.apply_upgrade("comfyui", config, catalog, home=home, dry_run=False)
    assert _git(clone, "rev-parse", "HEAD") == record.installed_version
    assert local_config.read_text() == "user model settings"


def _wheel(root: Path, version: str, content: str):
    package = "faster_whisper"
    metadata = f"{package}-{version}.dist-info"
    files = {
        f"{package}/__init__.py": content,
        f"{metadata}/METADATA": f"Metadata-Version: 2.1\nName: faster-whisper\nVersion: {version}\n",
        f"{metadata}/WHEEL": "Wheel-Version: 1.0\nRoot-Is-Purelib: true\nTag: py3-none-any\n",
    }
    files[f"{metadata}/RECORD"] = "".join(f"{name},,\n" for name in [*files, f"{metadata}/RECORD"])
    with ZipFile(root / f"{package}-{version}-py3-none-any.whl", "w") as wheel:
        for name, data in files.items():
            wheel.writestr(name, data)


async def test_pip_venv_applies_real_local_wheel_and_rolls_back_bad_import(config, storage, tmp_path, monkeypatch):
    home = tmp_path / "user"
    venv = home / "audio-venv"
    await asyncio.to_thread(subprocess.run, [sys.executable, "-m", "venv", "--without-pip", str(venv)], check=True)
    python = venv / "bin/python"
    wheelhouse = tmp_path / "wheels"
    wheelhouse.mkdir()
    env = upgrades.build_subprocess_env(config.storage)
    Path(env["TMPDIR"]).mkdir(parents=True)
    overrides = {"UV_NO_INDEX": "1", "UV_FIND_LINKS": str(wheelhouse), "UV_PYTHON_DOWNLOADS": "never"}
    for key, value in overrides.items():
        monkeypatch.setenv(key, value)
    _wheel(wheelhouse, "1.0.0", "")
    setup = await asyncio.to_thread(
        subprocess.run,
        ["uv", "pip", "install", "--python", str(python), "faster-whisper==1.0.0"],
        env=env | overrides, capture_output=True, check=False,
    )
    assert setup.returncode == 0, setup.stderr
    _wheel(wheelhouse, "2.0.0", "")
    catalog = ModelCatalog(models=[_model("faster_whisper", storage.models_root, python_executable=str(python))])
    result = await upgrades.apply_upgrade("faster_whisper", config, catalog, home=home, dry_run=False)
    assert result.installed_version == "faster-whisper 2.0.0"
    _wheel(wheelhouse, "3.0.0", "raise ImportError('fixture failure')")
    with pytest.raises(upgrades.UpgradeError, match="Previous installation restored"):
        await upgrades.apply_upgrade("faster_whisper", config, catalog, home=home, dry_run=False)
    plan = await upgrades.plan_upgrade("faster_whisper", config, catalog, home=home)
    assert plan.current_version == "faster-whisper 2.0.0"
    history = config.database.path.with_name("upgrade-history.json")
    assert [row["outcome"] for row in json.loads(history.read_text())] == ["applied", "rolled_back"]
    assert str(python) not in history.read_text()


async def test_upgrade_drains_and_blocks_leases(config, catalog, registry, guard, memory):
    scheduler = MemoryLeaseScheduler(config.memory, catalog, registry, guard, lambda: memory)
    async with scheduler.lease("warm-a"):
        draining = asyncio.create_task(_maintenance(scheduler))
        await asyncio.sleep(0)
        with pytest.raises(ModelBusyError, match="maintenance"):
            await scheduler.acquire("warm-a")
    await draining
    async with scheduler.lease("warm-a"):
        assert scheduler.status()["loaded_slots"]


async def _maintenance(scheduler):
    async with scheduler.engine_maintenance({"mock"}):
        assert not scheduler.status()["loaded_slots"]
        with pytest.raises(ModelBusyError, match="maintenance"):
            await scheduler.acquire("warm-a")


async def test_remote_client_ignores_environment_proxy(config, storage, tmp_path, monkeypatch):
    constructor = httpx.AsyncClient
    attempted = []

    def respond(request):
        if request.url.path.endswith("/releases/latest"):
            return httpx.Response(200, json=_release("llama_cpp", "b12888", b"fixture"))
        return httpx.Response(503)

    def client(**kwargs):
        attempted.append(kwargs.get("trust_env", True))
        if kwargs.get("trust_env", True):
            raise ImportError("SOCKS support missing")
        return constructor(transport=httpx.MockTransport(respond), **kwargs)

    monkeypatch.setattr(httpx, "AsyncClient", client)
    report = await upgrades.run_doctor(config, EMPTY, home=tmp_path / "user", check_remote=True)
    assert attempted == [False]
    assert report.engines[0].remote_versions == {"llama_cpp": "b12888"}
    assert "remote_check_error: comfyui" in report.engines[6].notes


def _release(engine, version, contents, suffix="tar.gz"):
    if engine == "splash":
        repo = "incoai/splash"
        name = f"splash-{version}-arm64-macos26.tar.gz"
    else:
        repo = "ggml-org/llama.cpp"
        name = f"llama-{version}-bin-macos-arm64.{suffix}"
    return {
        "tag_name": version, "assets": [{
            "name": name, "size": len(contents), "digest": f"sha256:{hashlib.sha256(contents).hexdigest()}",
            "browser_download_url": f"https://github.com/{repo}/releases/download/{version}/{name}",
        }],
    }


@pytest.fixture
def release_http(monkeypatch):
    async_client = httpx.AsyncClient
    sync_client = httpx.Client

    def install(engine, release, contents, *, nightly=False):
        calls = []

        def respond(request):
            url = str(request.url)
            calls.append(url)
            if url == upgrades.REMOTE_APIS[engine][0]:
                return httpx.Response(200, json={"tag_name": "v1.0.0", "assets": []} if nightly else release)
            if nightly and url == upgrades.LLAMA_RELEASES:
                return httpx.Response(200, json=[release])
            if url == "https://api.github.com/repos/ggml-org/llama.cpp/releases/assets/42":
                assert request.headers["accept"] == "application/octet-stream"
                return httpx.Response(302, headers={"Location": "https://release-assets.githubusercontent.com/fixture"})
            if url == "https://release-assets.githubusercontent.com/fixture":
                return httpx.Response(200, content=contents)
            if url == release["assets"][0]["browser_download_url"]:
                return httpx.Response(200, content=contents)
            raise AssertionError(url)

        def client(constructor, **kwargs):
            assert not kwargs.get("trust_env", True)
            return constructor(transport=httpx.MockTransport(respond), **kwargs)

        monkeypatch.setattr(httpx, "AsyncClient", lambda **kw: client(async_client, **kw))
        monkeypatch.setattr(httpx, "Client", lambda **kw: client(sync_client, **kw))
        monkeypatch.setattr(upgrades.platform, "system", lambda: "Darwin")
        monkeypatch.setattr(upgrades.platform, "machine", lambda: "arm64")
        return calls

    return install


def _llama_bundle(suffix, version, *, escape=False):
    destination = BytesIO()
    filename = "../escape/llama-server" if escape else f"llama-{version}/llama-server"
    executable = f"#!/bin/sh\nprintf '%s\\n' 'build {version[1:]}'\n".encode()
    if suffix == "zip":
        with ZipFile(destination, "w") as bundle:
            info = ZipInfo(filename)
            info.create_system = 3
            info.external_attr = 0o100755 << 16
            bundle.writestr(info, executable)
    else:
        with tarfile.open(fileobj=destination, mode="w:gz") as bundle:
            info = tarfile.TarInfo(filename)
            info.mode = 0o755
            info.size = len(executable)
            bundle.addfile(info, BytesIO(executable))
    return destination.getvalue()


def test_release_range_download_keeps_file_order_and_verifies_size(tmp_path, monkeypatch):
    contents = b"ordered release bytes"
    url = "https://api.github.com/repos/ggml-org/llama.cpp/releases/assets/42"
    release = upgrades.ReleaseAsset("b9", "fixture", "https://github.com", len(contents),
                                    hashlib.sha256(contents).hexdigest(), url)
    client = httpx.Client
    attempts = []

    def respond(request):
        start, end = map(int, request.headers["range"].removeprefix("bytes=").split("-"))
        attempts.append(start)
        if start == 8 and attempts.count(start) == 1:
            raise httpx.ReadTimeout("temporary CDN read failure", request=request)
        return httpx.Response(206, content=contents[start:end + 1],
                              headers={"Content-Range": f"bytes {start}-{end}/{len(contents)}"})

    monkeypatch.setattr(upgrades, "RELEASE_BLOCK_SIZE", 4)
    monkeypatch.setattr(httpx, "Client", lambda **kw: client(transport=httpx.MockTransport(respond), **kw))
    path = tmp_path / "download"
    upgrades._download_release(release, path)
    assert path.read_bytes() == contents
    assert attempts.count(8) == 2 and attempts.count(0) == 1


@pytest.mark.parametrize("suffix", ["tar.gz", "zip"])
async def test_llama_official_release_bootstraps_current(config, storage, tmp_path, release_http, suffix):
    home = tmp_path / "user"
    lib = home / ".local/lib"
    fallback = lib / "llama-b12631/llama-server"
    _binary(fallback, "build 12631")
    catalog = ModelCatalog(models=[_model("llama_cpp", storage.models_root)])
    contents = _llama_bundle(suffix, "b12723")
    release = _release("llama_cpp", "b12723", contents, suffix)
    if suffix == "tar.gz":
        release["assets"][0]["id"] = 42
    calls = release_http("llama_cpp", release, contents, nightly=True)
    link = lib / "llama-current"
    plan = await upgrades.plan_upgrade("llama_cpp", config, catalog, home=home)
    assert plan.availability == "check_remote" and not plan.safe_auto_apply
    assert not link.exists() and not calls and default_executable(home) == fallback
    plan = await upgrades.plan_upgrade("llama_cpp", config, catalog, home=home, check_remote=True)
    assert plan.strategy == "github_release" and plan.safe_auto_apply and plan.target_version == "b12723"
    assert upgrades.LLAMA_RELEASES in calls and len(calls) == 2 and not link.exists()
    record = await upgrades.apply_upgrade("llama_cpp", config, catalog, home=home, dry_run=False, check_remote=True)
    assert record.outcome == "applied" and record.installed_version == "b12723"
    assert record.rollback_commands == ['rm "$HOME/.local/lib/llama-current"']
    assert link.readlink() == Path("llama-b12723") and default_executable(home) == link / "llama-server"
    assert ("https://release-assets.githubusercontent.com/fixture" in calls) == (suffix == "tar.gz")
    assert upgrades._binary_version("llama_cpp", fallback) == "b12631"
    plan = await upgrades.plan_upgrade("llama_cpp", config, catalog, home=home, check_remote=True)
    assert plan.availability == "current" and not plan.safe_auto_apply


@pytest.mark.parametrize("existing_link", [True, False])
async def test_llama_release_postcheck_rolls_back(
    config, storage, tmp_path, release_http, monkeypatch, existing_link,
):
    home = tmp_path / "user"
    lib = home / ".local/lib"
    fallback = lib / "llama-b12631/llama-server"
    _binary(fallback, "build 12631")
    link = lib / "llama-current"
    if existing_link:
        link.symlink_to("llama-b12631")
    contents = _llama_bundle("tar.gz", "b12723")
    release_http("llama_cpp", _release("llama_cpp", "b12723", contents), contents)
    with monkeypatch.context() as failed:
        failed.setattr(upgrades, "_version_after_switch", lambda *_: None)
        with pytest.raises(upgrades.UpgradeError, match="Previous installation restored") as error:
            await upgrades.apply_upgrade("llama_cpp", config, EMPTY, home=home, dry_run=False, check_remote=True)
    assert error.value.outcome == "rolled_back"
    assert default_executable(home).resolve() == fallback
    assert not (lib / "llama-b12723").exists()
    assert link.is_symlink() == existing_link
    if existing_link:
        assert link.readlink() == Path("llama-b12631")
    assert upgrades.recent_upgrade_history(config, EMPTY)[0].outcome == "rolled_back"
    retry = await upgrades.apply_upgrade("llama_cpp", config, EMPTY, home=home, dry_run=False, check_remote=True)
    assert retry.outcome == "applied" and link.readlink() == Path("llama-b12723")


@pytest.mark.parametrize("failure", ["checksum", "zip", "tar.gz", "existing"])
async def test_llama_release_rejects_invalid_artifacts(config, llama, release_http, failure):
    home, lib, link, catalog = llama
    suffix = "zip" if failure == "zip" else "tar.gz"
    contents = _llama_bundle(suffix, "b130", escape=failure in {"zip", "tar.gz"})
    release = _release("llama_cpp", "b130", contents, suffix)
    target = lib / "llama-b130"
    if failure == "existing":
        target.mkdir()
        (target / "owner-data").write_text("original")
    release_http("llama_cpp", release, contents[::-1] if failure == "checksum" else contents)
    with pytest.raises(upgrades.UpgradeError) as error:
        await upgrades.apply_upgrade("llama_cpp", config, catalog, home=home, dry_run=False, check_remote=True)
    assert error.value.outcome == "failed"
    assert link.readlink() == Path("llama-b100")
    assert not list(lib.glob(".tarmac-release-*")) and not (lib / "escape").exists()
    if failure == "existing":
        assert (target / "owner-data").read_text() == "original"
    else:
        assert not target.exists()


async def test_splash_script_upgrade_and_rollback(config, storage, tmp_path, monkeypatch, release_http):
    home = tmp_path / "user"
    lib = home / ".local/lib"
    link = lib / "splash-current"

    def runtime(version):
        root = lib / f"splash-{version}"
        _binary(root / "engine/splash", version)
        _binary(root / "python/bin/python3", "fixture")
        (root / "server").mkdir()
        (root / "server/server.py").touch()
        (root / "release.json").write_text(json.dumps({"version": version}))
        return root

    old = runtime("1.7.0")
    new = runtime("1.7.3")
    link.symlink_to(old)
    script = home / upgrades.SPLASH_UPDATER
    script.parent.mkdir(parents=True)
    script.touch()
    archive = b"fixture splash archive"
    release_http("splash", _release("splash", "1.7.3", archive), archive)
    monkeypatch.setattr(upgrades, "_splash_running", lambda: False)
    events = []
    draining = False
    succeed = False

    class Scheduler:
        @asynccontextmanager
        async def engine_maintenance(self, engines):
            nonlocal draining
            assert engines == {"splash"}
            draining = True
            try:
                yield
            finally:
                draining = False

    def updater(path, action, running, args, env):
        assert draining and path == script and running is False
        events.append(action)
        if action == "apply":
            flag, version, archive_flag, archive_path = args
            assert (flag, version, archive_flag) == ("--expected", "1.7.3", "--archive")
            assert Path(archive_path).read_bytes() == archive
            assert Path(archive_path).is_relative_to(storage.outputs_root) and env["UV_CACHE_DIR"] == str(
                storage.caches_root / "uv",
            )
            upgrades._switch(link, new)
            return succeed
        if action == "restore":
            assert args == [str(old), str(new)]
            upgrades._switch(link, old)
        return True

    monkeypatch.setattr(upgrades, "_splash_call", updater)
    catalog = ModelCatalog(models=[_model("splash", storage.models_root)])
    preview = await upgrades.plan_upgrade("splash", config, catalog, home=home, check_remote=True)
    assert preview.strategy == "script_updater" and preview.safe_auto_apply and preview.target_version == "1.7.3"
    assert events == [] and link.resolve() == old
    kwargs = {"home": home, "scheduler": Scheduler(), "dry_run": False, "check_remote": True}
    with pytest.raises(upgrades.UpgradeError, match="Previous installation restored") as error:
        await upgrades.apply_upgrade("splash", config, catalog, **kwargs)
    assert error.value.outcome == "rolled_back"
    assert events == ["apply", "restore", "verify"] and link.resolve() == old
    succeed = True
    result = await upgrades.apply_upgrade("splash", config, catalog, **kwargs)
    assert result.outcome == "applied" and link.resolve() == new
    assert "splash-1.7.0" in result.rollback_commands[0]
    assert [item.outcome for item in upgrades.recent_upgrade_history(config, catalog)] == ["applied", "rolled_back"]


@pytest.mark.parametrize("running", [False, True])
def test_splash_driver_limits_restart_to_registered_service(tmp_path, monkeypatch, running):
    path = tmp_path / "splash-update.py"
    output = tmp_path / "output"
    path.write_text(
        "import sys\n"
        "from pathlib import Path\n"
        "LOCAL = None\n"
        f"STATE = Path({str(tmp_path / 'splash-state')!r})\n"
        "def local_api(path, timeout):\n"
        "    assert path == '/status' and timeout == 5\n"
        "    return {'ready': True}\n"
        "def main():\n"
        "    start()\n"
        f"    assert bool(acceptance()) == {running!r}\n"
        "    assert STATE.name.startswith('splash-receipt-')\n"
        f"    Path({str(output)!r}).write_text(' '.join(sys.argv[1:]))\n",
    )
    commands = []
    monkeypatch.setattr(splash_upgrade, "is_running", lambda: running)
    monkeypatch.setattr(splash_upgrade.subprocess, "run", lambda args, **kwargs: commands.append(args))
    monkeypatch.setattr(sys, "argv", [
        "driver", "apply", str(path), "running" if running else "stopped", "--expected", "1.7.3",
    ])
    splash_upgrade.main()
    assert output.read_text() == "apply --expected 1.7.3"
    expected = ["/bin/launchctl", "kickstart", f"gui/{os.getuid()}/local.splash.qwen-uncensored"]
    assert commands == ([expected] if running else [])


@pytest.mark.parametrize("provenance", ["direct", "index"])
async def test_h3metal_provenance_controls_pypi_upgrade(config, storage, tmp_path, monkeypatch, provenance):
    home = tmp_path / "user"
    venv = storage.external_root / "AI/h3metal/venv"
    python = venv / "bin/python"
    _binary(python, "fixture python")
    (venv / "pyvenv.cfg").touch()
    _binary(home / ".local/bin/h3metal", "h3metal 0.6.4")
    monkeypatch.setattr(upgrades, "_package_versions", lambda *_: {"h3metal": "0.6.4"})
    run = upgrades._run
    monkeypatch.setattr(upgrades, "_run", lambda args, **kw: provenance if args[0] == str(python) else run(args, **kw))

    async def remote(installs):
        for install in installs:
            if install.dependencies:
                install.health.remote_versions["h3metal"] = "0.6.5"

    monkeypatch.setattr(upgrades, "_remote", remote)
    plan = await upgrades.plan_upgrade("h3metal", config, EMPTY, home=home, check_remote=True)
    assert plan.safe_auto_apply == (provenance == "index")
    assert plan.strategy == ("pip_venv" if provenance == "index" else "manual")
