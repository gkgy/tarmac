"""Manage the local gateway and its per-user macOS launcher."""

import fcntl
import logging
import os
import plistlib
import re
import shlex
import shutil
import signal
import subprocess
import sys
import tempfile
import time
from collections.abc import Iterator
from contextlib import contextmanager, suppress
from dataclasses import dataclass
from datetime import UTC, datetime
from pathlib import Path

import httpx
from pydantic import BaseModel, Field, ValidationError

from tarmac.config import (
    ServerConfig,
    TarmacConfig,
    load_tarmac_config,
    resolve_tarmac_home,
)
from tarmac.core.launcher_icon import write_icns
from tarmac.core.volume import VolumeGuard

_LOG = logging.getLogger(__name__)
_BUNDLE_ID = "local.tarmac.launcher"
_WRAPPER_MARKER = "# TARMAC_MANAGED_WRAPPER"
_COMMANDS = ("tarmac", "tarmacd", "tarmac-mcp")
_LSREGISTER = Path(
    "/System/Library/Frameworks/CoreServices.framework/Frameworks/"
    "LaunchServices.framework/Support/lsregister"
)
_MDIMPORT = Path("/usr/bin/mdimport")
_CODESIGN = Path("/usr/bin/codesign")
_SWIFTC = Path("/usr/bin/swiftc")
_CHECK_INTERVAL = 0.25
_LOG_LOCATION = Path("Library/Logs/Tarmac/tarmacd.log")



class LauncherError(RuntimeError):
    pass


@dataclass(frozen=True)
class LaunchResult:
    url: str
    started: bool
    pid: int | None
    log_path: Path | None


class _DaemonState(BaseModel):
    pid: int = Field(strict=True, ge=2)
    host: str
    port: int = Field(ge=1, le=65535)
    url: str
    started_at: datetime
    log_path: Path
    project_root: Path
    command: str
    process_started_at: str


def dashboard_url(server: ServerConfig) -> str:
    host = {"0.0.0.0": "127.0.0.1", "::": "::1"}.get(server.host, server.host)
    return f"http://{f'[{host}]' if ':' in host else host}:{server.port}"


@contextmanager
def _locked_state(state_dir: Path | None) -> Iterator[Path]:
    root = state_dir if state_dir is not None else Path.home() / "Library/Application Support/Tarmac"
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    lock = os.open(root / "daemon.lock", os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
    with os.fdopen(lock, "rb") as stream:
        fcntl.flock(stream, fcntl.LOCK_EX)
        yield root / "daemon.json"


def _read_state(path: Path) -> _DaemonState | None:
    try:
        return _DaemonState.model_validate_json(path.read_bytes())
    except FileNotFoundError:
        return None
    except ValidationError as exc:
        raise LauncherError(f"Invalid Tarmac daemon state at {path}") from exc


def _write_file(path: Path, content: bytes, mode: int) -> None:
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as stream:
        temporary = Path(stream.name)
        try:
            stream.write(content)
            stream.flush()
            os.fchmod(stream.fileno(), mode)
            temporary.replace(path)
        finally:
            temporary.unlink(missing_ok=True)


def _process_identity(pid: int) -> tuple[str, str] | None:
    result = subprocess.run(
        ["/bin/ps", "-ww", "-p", str(pid), "-o", "stat=", "-o", "lstart=", "-o", "command="],
        capture_output=True, text=True, check=False,
    )
    fields = result.stdout.strip().split(maxsplit=6)
    if not fields and result.returncode == 1 and not result.stderr:
        return None
    if result.returncode or len(fields) != 7:
        raise LauncherError(f"Could not verify Tarmac PID {pid}: {result.stderr.strip() or 'unexpected ps output'}")
    if fields[0].startswith("Z"):
        return None
    return fields[6], " ".join(fields[1:6])


def _owns_process(state: _DaemonState, identity: tuple[str, str]) -> bool:
    return state.command.endswith("/tarmacd") and identity == (state.command, state.process_started_at)


def _health(client: httpx.Client, url: str, timeout: float = 0.5) -> httpx.Response | None:
    try:
        response = client.get(f"{url}/health", timeout=timeout)
        return response if response.status_code == 200 else None
    except httpx.RequestError:
        return None


def _health_pid(response: httpx.Response | None) -> int | None:
    if response is not None:
        with suppress(ValueError):
            pid = int(response.headers.get("X-Tarmac-Pid", "0"))
            return pid if pid >= 2 else None
    return None


def _is_legacy_gateway(client: httpx.Client, url: str) -> bool:
    try:
        document = client.get(f"{url}/openapi.json", timeout=0.5).raise_for_status().json()
        return document["info"]["title"] == "Tarmac" and "/api/memory/evict-all" in document["paths"]
    except (httpx.HTTPError, ValueError, KeyError, TypeError):
        return False


def _open_log(config: TarmacConfig):
    guard = VolumeGuard(config.storage)
    if guard.status().healthy:
        path = config.storage.outputs_root / "logs/tarmacd.log"
        try:
            external = config.storage.external_root.resolve()
            path = path.resolve()
            if path.is_relative_to(external):
                path.parent.mkdir(parents=True, exist_ok=True)
                if guard.status().healthy and path.parent.stat().st_dev == external.stat().st_dev:
                    return path, path.open("ab")
        except (OSError, RuntimeError) as exc:
            _LOG.warning("Could not open Tarmac SSD log %s: %s", path, exc)
    path = Path.home() / _LOG_LOCATION
    path.parent.mkdir(parents=True, exist_ok=True)
    return path, path.open("ab")


def _start_daemon(config: TarmacConfig, url: str, wait_sec: float, path: Path, client: httpx.Client) -> LaunchResult:
    root = resolve_tarmac_home()
    daemon = Path(sys.executable).with_name("tarmacd")
    if not os.access(daemon, os.X_OK):
        raise LauncherError(f"Tarmac daemon executable is missing: {daemon}")
    args = [sys.executable, str(daemon)]
    log_path, log = _open_log(config)
    with log:
        child = subprocess.Popen(
            args, cwd=root, env=os.environ | {"TARMAC_HOME": str(root)},
            stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT, start_new_session=True,
        )
    recorded = False
    try:
        identity = _process_identity(child.pid)
        if identity is None or identity[0] != " ".join(args):
            raise LauncherError(f"Could not identify tarmacd PID {child.pid}; see {log_path}")
        state = _DaemonState(
            pid=child.pid, host=config.server.host, port=config.server.port, url=url,
            started_at=datetime.now(UTC), log_path=log_path, project_root=root,
            command=identity[0], process_started_at=identity[1],
        )
        _write_file(path, state.model_dump_json().encode(), 0o600)
        recorded = True

        deadline = time.monotonic() + wait_sec
        while True:
            status = child.poll()
            if status is not None:
                raise LauncherError(f"tarmacd exited with status {status}; see {log_path}")
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise LauncherError(f"tarmacd did not become healthy at {url} in {wait_sec:g}s; see {log_path}")
            health = _health(client, url, min(_CHECK_INTERVAL, remaining))
            if _health_pid(health) == child.pid:
                return LaunchResult(f"{url}/", True, child.pid, log_path)
            time.sleep(min(_CHECK_INTERVAL, max(0, deadline - time.monotonic())))
    except (LauncherError, OSError, KeyboardInterrupt):
        if child.poll() is None:
            child.terminate()
        with suppress(subprocess.TimeoutExpired):
            child.wait(timeout=1)
            if recorded:
                path.unlink(missing_ok=True)
        raise


def open_dashboard(
    config: TarmacConfig, *, open_browser: bool = True, wait_sec: float = 15.0, state_dir: Path | None = None,
) -> LaunchResult:
    url = dashboard_url(config.server)
    with _locked_state(state_dir) as path, httpx.Client(trust_env=False) as client:
        state = _read_state(path)
        health = _health(client, url)
        if health is not None:
            pid = _health_pid(health)
            if pid is None and not _is_legacy_gateway(client, url):
                raise LauncherError(f"Another service is responding at {url}; Tarmac was not started")
            log = state.log_path if state and state.pid == pid and state.url == url else None
            result = LaunchResult(f"{url}/", False, pid, log)
        else:
            if state:
                identity = _process_identity(state.pid)
                if identity is not None and _owns_process(state, identity):
                    raise LauncherError(f"Managed tarmacd PID {state.pid} is already running at {state.url}; see {state.log_path}")
            result = _start_daemon(config, url, wait_sec, path, client)
    if open_browser:
        opened = subprocess.run(["/usr/bin/open", result.url], capture_output=True, text=True, check=False)
        if opened.returncode:
            raise LauncherError(f"Could not open {result.url}: {opened.stderr.strip()}")
    return result


def stop_daemon(
    config: TarmacConfig, *, state_dir: Path | None = None, timeout_sec: float = 10.0,
) -> int | None:
    with _locked_state(state_dir) as path:
        state = _read_state(path)
        if state is None:
            return None
        expected_url = dashboard_url(ServerConfig(host=state.host, port=state.port))
        if expected_url != state.url or dashboard_url(config.server) != state.url:
            raise LauncherError(f"Managed tarmacd is configured for {state.url}; use its original Tarmac configuration")
        identity = _process_identity(state.pid)
        if identity is None:
            path.unlink()
            return None
        if not _owns_process(state, identity):
            raise LauncherError(f"Refusing to stop PID {state.pid}: it is not the recorded Tarmac daemon")

        with httpx.Client(trust_env=False, timeout=1) as client:
            if _health_pid(_health(client, state.url)) == state.pid:
                try:
                    client.post(f"{state.url}/api/memory/evict-all", params={"include_micro": "true"}).raise_for_status()
                except httpx.HTTPError as exc:
                    _LOG.warning("Could not evict models before stopping tarmacd PID %s: %s", state.pid, exc)
        if _process_identity(state.pid) == identity:
            with suppress(ProcessLookupError):
                os.kill(state.pid, signal.SIGTERM)
        deadline = time.monotonic() + timeout_sec
        while _process_identity(state.pid) == identity:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise LauncherError(f"tarmacd PID {state.pid} is still shutting down; see {state.log_path}")
            time.sleep(min(_CHECK_INTERVAL, remaining))
        path.unlink()
        return state.pid


def _install_paths(home: Path | None) -> tuple[Path, tuple[Path, ...]]:
    root = home if home is not None else Path.home()
    app = (root if home is not None else Path("/")) / "Applications/Tarmac.app"
    return app, tuple(root / ".local/bin" / name for name in _COMMANDS)


def _owned_app(path: Path) -> bool:
    contents = path / "Contents"
    info = contents / "Info.plist"
    if path.is_symlink() or contents.is_symlink() or info.is_symlink() or not info.is_file():
        return False
    try:
        with info.open("rb") as stream:
            metadata = plistlib.load(stream)
            return isinstance(metadata, dict) and metadata.get("CFBundleIdentifier") == _BUNDLE_ID
    except (OSError, ValueError, plistlib.InvalidFileException):
        return False


def _owned_wrapper(path: Path) -> bool:
    if path.is_symlink() or not path.is_file():
        return False
    try:
        with path.open("rb") as stream:
            return stream.readline(64) == b"#!/bin/sh\n" and stream.readline(128).rstrip() == _WRAPPER_MARKER.encode()
    except OSError:
        return False


def _wrapper(project: Path, name: str) -> bytes:
    return (
        f"#!/bin/sh\n{_WRAPPER_MARKER}\n"
        f"export TARMAC_HOME={shlex.quote(str(project))}\n"
        f'exec {shlex.quote(str(project / ".venv/bin" / name))} "$@"\n'
    ).encode()


def _compile_desktop(executable: Path) -> None:
    sources = sorted((Path(__file__).resolve().parents[1] / "desktop").glob("*.swift"))
    if not sources or not _SWIFTC.is_file():
        raise LauncherError("Building Tarmac requires the desktop Swift sources and Xcode Command Line Tools")
    try:
        subprocess.run(
            [str(_SWIFTC), "-parse-as-library", "-O", "-target", f"{os.uname().machine}-apple-macos14.0",
             *map(str, sources), "-o", str(executable)], capture_output=True, text=True, check=True, timeout=240,
        )
    except subprocess.CalledProcessError as exc:
        raise LauncherError(f"Tarmac desktop build failed: {exc.stderr.strip()}") from exc


def _write_bundle(app: Path, project: Path) -> None:
    contents = app / "Contents"
    resources = contents / "Resources"
    executable = contents / "MacOS/Tarmac"
    resources.mkdir(parents=True)
    executable.parent.mkdir()
    _compile_desktop(executable)
    config = project / "config/tarmac.yaml"
    server = load_tarmac_config(config).server if config.is_file() else ServerConfig(host="127.0.0.1", port=19000)
    metadata = {
        "CFBundleDevelopmentRegion": "zh_CN",
        "CFBundleDisplayName": "Tarmac",
        "CFBundleExecutable": executable.name,
        "CFBundleIconFile": "Tarmac",
        "CFBundleIdentifier": _BUNDLE_ID,
        "CFBundleInfoDictionaryVersion": "6.0",
        "CFBundleName": "Tarmac",
        "CFBundlePackageType": "APPL",
        "CFBundleShortVersionString": "0.7.7",
        "CFBundleVersion": "0.7.7",
        "TarmacGatewayURL": dashboard_url(server),
        "LSMultipleInstancesProhibited": True,
        "LSApplicationCategoryType": "public.app-category.utilities",
        "LSMinimumSystemVersion": "14.0",
        "NSHighResolutionCapable": True,
    }
    _write_file(contents / "Info.plist", plistlib.dumps(metadata), 0o644)
    write_icns(resources / "Tarmac.icns")
    package = Path(__file__).resolve().parents[1]
    shutil.copyfile(package / "desktop/Airfield.js", resources / "Airfield.js")
    # The native hangar uses the web console's exact three model silhouettes.
    dashboard = (package / "gateway/static/dashboard.html").read_text(encoding="utf-8")
    for tier in ("exclusive", "warm", "micro"):
        path = re.search(rf'^  {tier}: "([Mm0-9a-zA-Z., -]+)",$', dashboard, re.MULTILINE)
        if not path:
            raise LauncherError(f"Missing dashboard aircraft silhouette: {tier}")
        svg = f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><path d="{path[1]}"/></svg>'
        _write_file(resources / f"{tier}.svg", svg.encode(), 0o644)
    if _CODESIGN.is_file() and os.access(_CODESIGN, os.X_OK):
        try:
            subprocess.run([str(_CODESIGN), "--force", "--sign", "-", str(app)], capture_output=True, check=True, timeout=15)
        except (OSError, subprocess.SubprocessError) as exc:
            raise LauncherError(f"Could not ad-hoc sign {app}: {exc}") from exc


def _check_install_targets(app: Path, wrappers: tuple[Path, ...], force: bool) -> None:
    if (app.exists() or app.is_symlink()) and not (force or _owned_app(app)):
        raise LauncherError(f"Refusing to overwrite non-Tarmac app {app}; use --force to replace it")
    for path in wrappers:
        if not (path.exists() or path.is_symlink()):
            continue
        if not (path.is_file() or path.is_symlink()):
            raise LauncherError(f"Refusing to replace non-file wrapper target {path}")
        if not (force or _owned_wrapper(path)):
            raise LauncherError(f"Refusing to overwrite non-Tarmac wrapper {path}; use --force to replace it")


def install_launcher(
    *, project_root: Path, home: Path | None = None, dry_run: bool = False, force: bool = False,
) -> tuple[Path, ...]:
    app, wrappers = _install_paths(home)
    targets = (app, *wrappers)
    _check_install_targets(app, wrappers, force)
    if dry_run:
        return targets
    project = project_root.resolve()
    for command in _COMMANDS:
        executable = project / ".venv/bin" / command
        if not executable.is_file() or not os.access(executable, os.X_OK):
            raise LauncherError(f"Missing Tarmac executable {executable}; prepare the project environment first")

    app.parent.mkdir(parents=True, exist_ok=True)
    wrappers[0].parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=app.parent, prefix=".tarmac-") as temporary:
        staged = Path(temporary) / app.name
        previous = Path(temporary) / "previous"
        _write_bundle(staged, project)
        _check_install_targets(app, wrappers, force)
        for wrapper in wrappers:
            content = _wrapper(project, wrapper.name)
            if not (_owned_wrapper(wrapper) and wrapper.read_bytes() == content and os.access(wrapper, os.X_OK)):
                _write_file(wrapper, content, 0o755)
        if app.exists() or app.is_symlink():
            app.rename(previous)
        try:
            staged.rename(app)
        except OSError:
            if previous.exists() or previous.is_symlink():
                previous.rename(app)
            raise
    if home is None:
        legacy = Path.home() / "Applications/Tarmac.app"
        if _owned_app(legacy) and legacy != app:
            if _LSREGISTER.is_file():
                subprocess.run([_LSREGISTER, "-u", legacy], check=False, capture_output=True, timeout=10)
            shutil.rmtree(legacy)
    if home is None and _LSREGISTER.is_file():
        try:
            subprocess.run([_LSREGISTER, "-f", app], capture_output=True, check=True, timeout=5)
        except (OSError, subprocess.SubprocessError) as exc:
            _LOG.warning("Could not register %s with macOS Launch Services: %s", app, exc)
    if home is None and _MDIMPORT.is_file():
        try:
            subprocess.run([str(_MDIMPORT), str(app)], capture_output=True, check=True, timeout=10)
        except (OSError, subprocess.SubprocessError) as exc:
            _LOG.warning("Could not trigger Spotlight mdimport for %s: %s", app, exc)
    return targets


def uninstall_launcher(*, home: Path | None = None) -> tuple[Path, ...]:
    app, wrappers = _install_paths(home)
    removed = []
    if _owned_app(app):
        shutil.rmtree(app)
        removed.append(app)
    for path in wrappers:
        if _owned_wrapper(path):
            path.unlink()
            removed.append(path)
    return tuple(removed)
