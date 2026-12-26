import json
import plistlib
import signal
import stat
import subprocess
import sys
from pathlib import Path
from unittest.mock import Mock

import httpx
import pytest

from tarmac.core import launcher
from tarmac.models import VolumeStatus

_DAEMON = Path(sys.executable).with_name("tarmacd")
_COMMAND = f"{sys.executable} {_DAEMON}"
_PID = 24680
_URL = "http://127.0.0.1:19000"
_STARTED = "Thu Nov 5 12:00:00 2026"


@pytest.fixture
def mock_http(monkeypatch):
    real_client = httpx.Client

    def install(handler):
        def client(**kwargs):
            assert kwargs.pop("trust_env") is False
            return real_client(trust_env=False, transport=httpx.MockTransport(handler), **kwargs)

        monkeypatch.setattr(launcher.httpx, "Client", client)

    return install


def _health(pid):
    return httpx.Response(200, headers={"X-Tarmac-Pid": str(pid)})


def _record(state_dir, project, *, pid=_PID):
    path = state_dir / "daemon.json"
    path.write_text(json.dumps({
        "pid": pid, "host": "127.0.0.1", "port": 19000, "url": _URL,
        "started_at": "2026-11-05T12:00:00Z", "log_path": str(project / "tarmacd.log"),
        "project_root": str(project), "command": _COMMAND, "process_started_at": _STARTED,
    }))
    return path


def test_open_uses_running_daemon_and_opens_browser(config, tmp_path, monkeypatch, mock_http):
    def handler(request):
        assert request.method == "GET"
        assert str(request.url) == f"{_URL}/health"
        return _health(_PID)

    mock_http(handler)
    _record(tmp_path, tmp_path)
    run = Mock(return_value=subprocess.CompletedProcess([], 0, "", ""))
    monkeypatch.setattr(launcher.subprocess, "run", run)
    monkeypatch.setattr(launcher.subprocess, "Popen", Mock(side_effect=AssertionError("unexpected spawn")))

    result = launcher.open_dashboard(config, state_dir=tmp_path)

    assert result == launcher.LaunchResult(f"{_URL}/", False, _PID, tmp_path / "tarmacd.log")
    assert run.call_args.args[0] == ["/usr/bin/open", f"{_URL}/"]


@pytest.mark.parametrize("title", ["Tarmac", "Other"])
def test_open_identifies_legacy_gateway_by_schema(config, tmp_path, monkeypatch, mock_http, title):
    def handler(request):
        if request.url.path == "/health":
            return httpx.Response(200, json={"status": "ok"})
        assert request.url.path == "/openapi.json"
        return httpx.Response(200, json={"info": {"title": title}, "paths": {"/api/memory/evict-all": {}}})

    mock_http(handler)
    monkeypatch.setattr(launcher.subprocess, "Popen", Mock(side_effect=AssertionError("unexpected spawn")))
    if title == "Tarmac":
        result = launcher.open_dashboard(config, state_dir=tmp_path, open_browser=False)
        assert result == launcher.LaunchResult(f"{_URL}/", False, None, None)
    else:
        with pytest.raises(launcher.LauncherError, match="Another service is responding"):
            launcher.open_dashboard(config, state_dir=tmp_path, open_browser=False)
    assert not (tmp_path / "daemon.json").exists()


@pytest.mark.parametrize("offline", [False, True])
def test_open_starts_detached_daemon(config, storage, tmp_path, monkeypatch, mock_http, offline):
    home = tmp_path / "home"
    monkeypatch.setattr(launcher.Path, "home", lambda: home)
    monkeypatch.setenv("TARMAC_HOME", str(tmp_path))
    if offline:
        monkeypatch.setattr(launcher.VolumeGuard, "status", lambda _: VolumeStatus(
            mounted=False, healthy=False, message="Unplugged",
        ))
    hits = []

    def handler(request):
        assert request.url.path == "/health"
        hits.append(request)
        if len(hits) == 1:
            return httpx.Response(503)
        # A foreign response alone cannot prove the new child is ready.
        return _health(_PID + 1 if len(hits) == 2 else _PID)

    mock_http(handler)
    monkeypatch.setattr(launcher, "_process_identity", lambda _: (_COMMAND, _STARTED))
    child = Mock(pid=_PID)
    child.poll.return_value = None
    spawn = Mock(return_value=child)
    monkeypatch.setattr(launcher.subprocess, "Popen", spawn)
    monkeypatch.setattr(launcher.subprocess, "run", Mock(side_effect=AssertionError("browser disabled")))
    state_dir = tmp_path / "state"

    result = launcher.open_dashboard(config, state_dir=state_dir, open_browser=False)

    log = home / "Library/Logs/Tarmac/tarmacd.log" if offline else storage.outputs_root / "logs/tarmacd.log"
    assert result == launcher.LaunchResult(f"{_URL}/", True, _PID, log)
    assert len(hits) == 3 and log.is_file()
    assert spawn.call_args.args == ([sys.executable, str(_DAEMON)],)
    assert spawn.call_args.kwargs["cwd"] == tmp_path
    assert spawn.call_args.kwargs["env"]["TARMAC_HOME"] == str(tmp_path)
    assert spawn.call_args.kwargs["start_new_session"] is True
    assert spawn.call_args.kwargs["stdin"] == subprocess.DEVNULL
    assert spawn.call_args.kwargs["stderr"] == subprocess.STDOUT
    state_path = state_dir / "daemon.json"
    state = json.loads(state_path.read_text())
    assert stat.S_IMODE(state_path.stat().st_mode) == 0o600
    assert (state["pid"], state["port"], state["log_path"], state["project_root"]) == (
        _PID, 19000, str(log), str(tmp_path),
    )


def test_open_reports_early_exit_and_removes_state(config, storage, tmp_path, monkeypatch, mock_http):
    mock_http(lambda _: httpx.Response(503))
    monkeypatch.setenv("TARMAC_HOME", str(tmp_path))
    monkeypatch.setattr(launcher, "_process_identity", lambda _: (_COMMAND, _STARTED))
    child = Mock(pid=_PID)
    child.poll.return_value = 7
    monkeypatch.setattr(launcher.subprocess, "Popen", Mock(return_value=child))

    with pytest.raises(launcher.LauncherError, match="exited with status 7; see .*tarmacd.log"):
        launcher.open_dashboard(config, state_dir=tmp_path, open_browser=False)

    child.terminate.assert_not_called()
    assert not (tmp_path / "daemon.json").exists()


def test_stop_only_evicts_and_signals_recorded_daemon(config, tmp_path, monkeypatch, mock_http):
    requests = []

    def handler(request):
        requests.append((request.method, str(request.url)))
        return _health(_PID) if request.method == "GET" else httpx.Response(200)

    mock_http(handler)
    path = _record(tmp_path, tmp_path)
    identity = (_COMMAND, _STARTED)
    ps = Mock(side_effect=[identity, identity, None])
    kill = Mock()
    monkeypatch.setattr(launcher, "_process_identity", ps)
    monkeypatch.setattr(launcher.os, "kill", kill)

    assert launcher.stop_daemon(config, state_dir=tmp_path) == _PID

    kill.assert_called_once_with(_PID, signal.SIGTERM)
    assert [call.args for call in ps.call_args_list] == [(_PID,)] * 3
    assert requests == [("GET", f"{_URL}/health"), ("POST", f"{_URL}/api/memory/evict-all?include_micro=true")]
    assert not path.exists()
    assert launcher.stop_daemon(config, state_dir=tmp_path) is None


@pytest.mark.parametrize("identity", [
    ("/usr/bin/other --target tarmacd", _STARTED), (_COMMAND, "Thu Nov 5 12:01:00 2026"),
])
def test_stop_refuses_reused_or_foreign_pid(config, tmp_path, monkeypatch, mock_http, identity):
    mock_http(Mock(side_effect=AssertionError("must not contact a foreign daemon")))
    path = _record(tmp_path, tmp_path)
    ps = Mock(return_value=subprocess.CompletedProcess([], 0, f"S {identity[1]} {identity[0]}\n", ""))
    monkeypatch.setattr(launcher.subprocess, "run", ps)
    kill = Mock()
    monkeypatch.setattr(launcher.os, "kill", kill)

    with pytest.raises(launcher.LauncherError, match=f"Refusing to stop PID {_PID}"):
        launcher.stop_daemon(config, state_dir=tmp_path)

    assert ps.call_args.args[0] == [
        "/bin/ps", "-ww", "-p", str(_PID), "-o", "stat=", "-o", "lstart=", "-o", "command=",
    ]
    kill.assert_not_called()
    assert path.is_file()


def test_stop_does_not_post_to_other_gateway_and_keeps_state_on_timeout(config, tmp_path, monkeypatch, mock_http):
    path = _record(tmp_path, tmp_path)
    monkeypatch.setattr(launcher, "_process_identity", lambda _: (_COMMAND, _STARTED))
    kill = Mock()
    monkeypatch.setattr(launcher.os, "kill", kill)

    def handler(request):
        assert request.method == "GET"
        return _health(_PID + 1)

    mock_http(handler)
    with pytest.raises(launcher.LauncherError, match="still shutting down"):
        launcher.stop_daemon(config, state_dir=tmp_path, timeout_sec=0)

    kill.assert_called_once_with(_PID, signal.SIGTERM)
    assert path.is_file()


@pytest.fixture
def launcher_project(tmp_path, monkeypatch):
    project = tmp_path / "project 'with spaces'"
    bin_dir = project / ".venv/bin"
    bin_dir.mkdir(parents=True)
    for name in ("tarmac", "tarmacd", "tarmac-mcp"):
        executable = bin_dir / name
        executable.write_text('#!/bin/sh\nprintf "%s\u005cn%s\u005cn" "$TARMAC_HOME" "$*"\n')
        executable.chmod(0o755)
    monkeypatch.setattr(launcher.shutil, "which", lambda _: None)
    monkeypatch.setattr(launcher, "_LSREGISTER", tmp_path / "unavailable")
    monkeypatch.setattr(launcher, "_MDIMPORT", tmp_path / "unavailable")
    monkeypatch.setattr(launcher, "_CODESIGN", tmp_path / "unavailable")
    monkeypatch.setattr(launcher, "_compile_desktop", lambda target: launcher._write_file(target, b"desktop", 0o755))
    return project


def test_install_launcher_bundle_wrappers_and_owned_uninstall(tmp_path, launcher_project, monkeypatch):
    home = tmp_path / "home"
    planned = launcher.install_launcher(project_root=launcher_project, home=home, dry_run=True)
    assert not home.exists()
    assert launcher.install_launcher(project_root=launcher_project, home=home) == planned
    app, *wrappers = planned
    assert app == home / "Applications/Tarmac.app"
    contents = app / "Contents"
    info = plistlib.loads((contents / "Info.plist").read_bytes())
    assert "LSUIElement" not in info
    assert info["CFBundleIdentifier"] == "local.tarmac.launcher"
    assert info["CFBundleName"] == info["CFBundleDisplayName"] == info["CFBundleIconFile"] == "Tarmac"
    assert info["CFBundleExecutable"] == "Tarmac"
    assert (info["CFBundleShortVersionString"], info["CFBundleVersion"]) == ("0.7.7", "0.7.7")
    resources = contents / "Resources"
    assert (resources / "Airfield.js").read_bytes() == (Path(launcher.__file__).parents[1] / "desktop/Airfield.js").read_bytes()
    for tier in ("exclusive", "warm", "micro"):
        assert b'<path d="M' in (resources / f"{tier}.svg").read_bytes()
    assert info["CFBundleInfoDictionaryVersion"] == "6.0"
    assert info["LSApplicationCategoryType"] == "public.app-category.utilities"
    assert info["NSHighResolutionCapable"] is True
    icon = (contents / "Resources/Tarmac.icns").read_bytes()
    assert icon.startswith(b"icns") and len(icon) == int.from_bytes(icon[4:8])
    assert all(slot in icon for slot in (b"icp4", b"ic08", b"ic10"))
    executable = contents / "MacOS/Tarmac"
    assert stat.S_IMODE(executable.stat().st_mode) == 0o755
    assert info["TarmacGatewayURL"] == _URL
    assert info["LSMultipleInstancesProhibited"] is True
    assert not (contents / "Resources/tarmac-launch.sh").exists()

    monkeypatch.setenv("UV_CACHE_DIR", str(tmp_path))
    for wrapper in wrappers:
        assert wrapper.parent == home / ".local/bin"
        assert stat.S_IMODE(wrapper.stat().st_mode) == 0o755
        assert "# TARMAC_MANAGED_WRAPPER" in wrapper.read_text()
        result = subprocess.run([wrapper, "status", "--flag"], cwd=tmp_path, capture_output=True, check=True, text=True)
        assert result.stdout.splitlines() == [str(launcher_project), "status --flag"]

    assert launcher.uninstall_launcher(home=home) == planned
    assert all(not path.exists() for path in planned)


def test_install_refuses_unowned_targets_and_uninstall_preserves_them(tmp_path, launcher_project):
    home = tmp_path / "home"
    app, wrapper, *others = launcher.install_launcher(project_root=launcher_project, home=home, dry_run=True)
    wrapper.parent.mkdir(parents=True)
    wrapper.write_text("user data\n")

    with pytest.raises(launcher.LauncherError, match="non-Tarmac wrapper"):
        launcher.install_launcher(project_root=launcher_project, home=home)
    assert not app.exists() and all(not path.exists() for path in others)

    app.mkdir(parents=True)
    (app / "notes").write_text("user app")
    with pytest.raises(launcher.LauncherError, match="non-Tarmac app"):
        launcher.install_launcher(project_root=launcher_project, home=home)
    assert launcher.uninstall_launcher(home=home) == ()
    assert (app / "notes").read_text() == "user app"
    assert wrapper.read_text() == "user data\n"

    assert launcher.install_launcher(project_root=launcher_project, home=home, force=True) == (app, wrapper, *others)
    assert not (app / "notes").exists()
    assert "# TARMAC_MANAGED_WRAPPER" in wrapper.read_text()


def test_desktop_compiles_native_macho(tmp_path):
    if sys.platform != "darwin":
        pytest.skip("macOS desktop build")
    executable = tmp_path / "Tarmac"
    launcher._compile_desktop(executable)
    assert executable.read_bytes()[:4] in {b"\xcf\xfa\xed\xfe", b"\xfe\xed\xfa\xcf", b"\xca\xfe\xba\xbe"}
