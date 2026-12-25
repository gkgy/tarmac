"""Read-only engine inventory and explicit, reversible engine maintenance."""

import asyncio
import fcntl
import hashlib
import json
import logging
import os
import platform
import plistlib
import re
import shutil
import stat
import subprocess
import sys
import tarfile
from collections.abc import Iterator
from concurrent.futures import ThreadPoolExecutor
from contextlib import asynccontextmanager, contextmanager
from dataclasses import dataclass, field
from datetime import UTC, date, datetime
from itertools import batched
from pathlib import Path
from tempfile import NamedTemporaryFile, TemporaryDirectory
from typing import Literal
from urllib.parse import urlsplit
from zipfile import BadZipFile, ZipFile

import httpx
from pydantic import BaseModel, Field

from tarmac.adapters.llama_cpp import default_executable
from tarmac.config import TarmacConfig
from tarmac.core.auto_router import validate_auto_route_config
from tarmac.core.memory import GIB
from tarmac.core.scheduler import MemoryLeaseScheduler
from tarmac.core.splash_upgrade import is_running as _splash_running
from tarmac.core.volume import VolumeGuard, VolumeUnavailableError, build_subprocess_env
from tarmac.models import ModelCatalog, ModelSpec, ResidencyTier, VolumeStatus
from tarmac.registry.consistency import ClientSyncReport, verify_client_sync_consistency
from tarmac.registry.migrate import plan_migration

logger = logging.getLogger(__name__)

ENGINES = (
    "llama_cpp", "splash", "omlx", "h3metal", "h3capp", "strata",
    "comfyui", "faster_whisper", "qwen3_tts", "ocr",
)
PACKAGES = {
    "faster_whisper": {"faster-whisper": "faster_whisper"},
    "qwen3_tts": {"mlx-audio": "mlx_audio", "mlx": "mlx.core"},
    "ocr": {"transformers": "transformers", "torch": "torch"},
    "h3metal": {"h3metal": "h3metal"},
}
REMOTE_APIS = {
    "llama_cpp": ("https://api.github.com/repos/ggml-org/llama.cpp/releases/latest", "tag_name"),
    "splash": ("https://api.github.com/repos/incoai/splash/releases/latest", "tag_name"),
    "comfyui": ("https://api.github.com/repos/comfyanonymous/ComfyUI/tags?per_page=1", "tags"),
    **{
        pkg: (f"https://pypi.org/pypi/{pkg}/json", "pypi")
        for pkg in ("faster-whisper", "mlx-audio", "mlx", "h3metal")
    },
}
DEFAULT_HISTORY = Path("data/upgrade-history.json")
VERSION = r"\d+(?:\.\d+)+(?:[a-zA-Z0-9.+!-]*)?"
VERSION_VALUE = re.compile(rf"(?:{VERSION}|b?\d+)", re.ASCII)
SHA = re.compile(r"[a-f0-9]{7,64}", re.ASCII)
LLAMA_DIR = re.compile(r"llama-(b\d+)", re.ASCII)
SPLASH_DIR = re.compile(rf"splash-({VERSION})", re.ASCII)
LLAMA_RELEASES = "https://api.github.com/repos/ggml-org/llama.cpp/releases?per_page=3"
RELEASE_BLOCK_SIZE = 512 * 1024
RELEASE_WORKERS = 6
RELEASE_VERSION_TIMEOUT = 20
SPLASH_UPDATER = Path(".local/share/splash-qwen/splash-update.py")
PUBLIC_INDEX_PROBE = """from importlib.metadata import distribution
import sys
package = distribution(sys.argv[1])
print("index" if not package.read_text("direct_url.json") and
      (package.read_text("INSTALLER") or "").strip() in {"pip", "uv"} else "direct")
"""
PYTHON_VERSIONS = """import importlib.metadata as metadata
import json
import sys
versions = {}
for name in sys.argv[1:]:
    try:
        versions[name] = metadata.version(name)
    except metadata.PackageNotFoundError:
        continue
print(json.dumps(versions))
"""


Outcome = Literal["applied", "rolled_back", "rollback_failed", "failed"]


class UpgradeError(RuntimeError):
    def __init__(self, message: str, *, outcome: Outcome | None = None):
        super().__init__(message)
        self.outcome = outcome


class Residue(BaseModel):
    name: str
    size_gib: float
    older: bool


class EngineHealth(BaseModel):
    engine: str
    version: str | None = None
    healthy: bool = False
    versions: dict[str, str] = Field(default_factory=dict)
    notes: list[str] = Field(default_factory=list)
    tips: list[str] = Field(default_factory=list)
    siblings: list[Residue] = Field(default_factory=list)
    reclaimable_gib: float = 0
    commit_date: date | None = None
    clean: bool | None = None
    remote_versions: dict[str, str] = Field(default_factory=dict)


class ModelHealth(BaseModel):
    model_id: str
    engine: str
    path_exists: bool
    notes: list[str] = Field(default_factory=list)


class DoctorReport(BaseModel):
    engines: list[EngineHealth]
    models: list[ModelHealth]
    volume: VolumeStatus
    caches_isolated: bool
    tips: list[str]
    legacy_warnings: list[str]
    client_sync: list[ClientSyncReport] = Field(default_factory=list)


Strategy = Literal["manual", "app_manual", "symlink_switch", "git_pull", "pip_venv", "script_updater", "github_release"]


class UpgradePlan(BaseModel):
    engine: str
    current_version: str | None
    target_version: str | None
    strategy: Strategy
    safe_auto_apply: bool
    requires_eviction: bool
    backup_note: str
    availability: Literal["check_remote", "current", "unavailable"] | None = None
    commands: list[str] = Field(default_factory=list)
    post_checks: list[str] = Field(default_factory=list)
    rollback_commands: list[str] = Field(default_factory=list)


class UpgradeRecord(BaseModel):
    engine: str
    strategy: Strategy
    started_at: datetime
    finished_at: datetime
    previous_version: str | None
    installed_version: str | None
    outcome: Outcome
    rollback_commands: list[str] = Field(default_factory=list)


@dataclass(frozen=True)
class ReleaseAsset:
    version: str
    name: str
    url: str
    size: int
    sha256: str
    api_url: str | None = None


@dataclass
class Installation:
    health: EngineHealth
    path: Path | None = None
    binary: str | None = None
    candidate: Path | None = None
    action_blocked: bool = False
    dependencies: dict[str, str] = field(default_factory=dict)
    running_from: set[Path] = field(default_factory=set)
    current_link: Path | None = None
    release: ReleaseAsset | None = None
    updater: Path | None = None


def parse_cli_version(engine: str, output: str) -> str | None:
    if engine == "llama_cpp":
        match = re.search(r"(?i)\bbuild[ \t]*[:=]?[ \t]*b?(\d+)\b", output)
        if not match:
            match = re.search(r"(?im)^version[ \t]*[:=]?[ \t]*b?(\d+)(?=[ \t]|$)", output)
        return f"b{match[1]}" if match else None
    pattern = re.compile(
        rf"(?i)(?:{re.escape(engine)}\s+)?(?:version\s*:?\s*)?v?({VERSION})(?:\s+.*)?",
    )
    for line in reversed(output.splitlines()):
        if match := pattern.fullmatch(line.strip()):
            return match[1]
    return None


def parse_bundle_version(contents: bytes) -> str | None:
    try:
        data = plistlib.loads(contents)
    except (ValueError, TypeError, plistlib.InvalidFileException):
        return None
    version = data.get("CFBundleShortVersionString") if isinstance(data, dict) else None
    return version if isinstance(version, str) and VERSION_VALUE.fullmatch(version) else None


def parse_package_versions(output: str, packages: dict[str, str]) -> dict[str, str]:
    try:
        data = json.loads(output)
    except ValueError:
        return {}
    if not isinstance(data, dict):
        return {}
    return {
        name: value for name, value in data.items()
        if name in packages and isinstance(value, str) and VERSION_VALUE.fullmatch(value)
    }


def parse_git_version(sha: str, committed: str) -> tuple[str | None, date | None]:
    try:
        committed_on = date.fromisoformat(committed.strip())
    except ValueError:
        committed_on = None
    sha = sha.strip()
    return (sha if SHA.fullmatch(sha) else None, committed_on)


def parse_remote_version(data: object, source: str) -> str | None:
    if source == "tags":
        first = data[0] if isinstance(data, list) and data else None
        value = first.get("name") if isinstance(first, dict) else None
    elif source == "pypi":
        info = data.get("info") if isinstance(data, dict) else None
        value = info.get("version") if isinstance(info, dict) else None
    else:
        value = data.get(source) if isinstance(data, dict) else None
    return value if isinstance(value, str) and VERSION_VALUE.fullmatch(value.removeprefix("v")) else None


def _run(
    args: list[str], *, timeout: float = 4, env: dict[str, str] | None = None, include_stderr: bool = False,
) -> str | None:
    try:
        result = subprocess.run(args, capture_output=True, timeout=timeout, env=env, check=False)
    except (OSError, subprocess.TimeoutExpired):
        return None
    if result.returncode:
        return None
    output = result.stdout + b"\n" + result.stderr if include_stderr else result.stdout
    decoded = output.decode(errors="replace")
    return decoded if "-z" in args else decoded.strip()


def _git(repo: Path, *args: str, timeout: float = 4) -> str | None:
    # Keep status read-only and disable repository hooks during an explicit upgrade.
    env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
    env.update(GIT_OPTIONAL_LOCKS="0", GIT_TERMINAL_PROMPT="0")
    return _run(
        ["git", "-C", str(repo), "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", *args], timeout=timeout, env=env,
    )


def _executable(path: Path) -> bool:
    return path.is_file() and os.access(path, os.X_OK)


def _binary_version(engine: str, path: Path, *, timeout: float = 4) -> str | None:
    if not _executable(path):
        return None
    return parse_cli_version(engine, _run([str(path), "--version"], timeout=timeout, include_stderr=True) or "")


def _splash_launchable(root: Path) -> bool:
    return (
        _executable(root / "engine/splash")
        and _executable(root / "python/bin/python3")
        and (root / "server/server.py").is_file()
    )


def _splash_version(root: Path) -> str | None:
    try:
        manifest = json.loads((root / "release.json").read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return None
    value = manifest.get("version") if isinstance(manifest, dict) else None
    return value if isinstance(value, str) and SPLASH_DIR.fullmatch(f"splash-{value}") else None


def _configured(model: ModelSpec | None, key: str, default: Path, home: Path) -> Path:
    value = model.engine_config.get(key) if model is not None else None
    if not isinstance(value, str) or not value:
        return default
    return home / value[2:] if value.startswith("~/") else Path(value).expanduser()


def _directories(root: Path) -> list[Path]:
    try:
        return sorted(path for path in root.iterdir() if not path.is_symlink() and path.is_dir())
    except OSError:
        return []


def _size_gib(root: Path, seen: set[tuple[int, int]] | None = None) -> float:
    if seen is None:
        seen = set()
    blocks = 0
    for directory, _, files in os.walk(root, followlinks=False):
        for name in files:
            path = Path(directory) / name
            try:
                stat = path.lstat()
            except OSError:
                continue
            key = (stat.st_dev, stat.st_ino)
            if not path.is_symlink() and key not in seen:
                seen.add(key)
                if stat.st_nlink == 1:
                    blocks += stat.st_blocks
    return round(blocks * 512 / GIB, 3)


def _version_key(version: str) -> tuple[int, ...] | None:
    plain = version.removeprefix("b").removeprefix("v")
    if not re.fullmatch(r"[0-9]+(?:\.[0-9]+)*", plain):
        return None
    return tuple(map(int, plain.split(".")))


def _binary_install(
    engine: str, models: list[ModelSpec], home: Path,
) -> Installation:
    lib = home / ".local/lib"
    splash = engine == "splash"
    binary = "engine/splash" if splash else "llama-server"
    pattern = SPLASH_DIR if splash else LLAMA_DIR
    key = "installation" if splash else "executable"
    default = lib / "splash-current" if splash else default_executable(home)
    def _llama_configured(model: ModelSpec | None) -> Path:
        if model is not None and isinstance(model.engine_config.get("server_bin"), str) and model.engine_config["server_bin"]:
            return _configured(model, "server_bin", default, home)
        return _configured(model, key, default, home)

    configured = {
        _configured(model, key, default, home) if splash else _llama_configured(model)
        for model in models or [None]
    }
    managed_splash = splash and any(model.engine_config.get("managed", False) for model in models)
    roots = {path if splash else path.parent for path in configured}
    paths = sorted(path / binary if splash else path for path in configured)
    report = EngineHealth(engine=engine)
    versions = set()
    active: set[Path] = set()
    for path in paths:
        root = (path.parent.parent if splash else path.parent).resolve()
        active.add(root)
        match = pattern.fullmatch(root.name)
        if not _executable(path):
            report.notes.append("Configured engine executable is missing or not executable.")
        elif managed_splash and not _splash_launchable(root):
            report.notes.append("Managed Splash is missing its launcher or server module.")
        elif splash and match:
            versions.add(match[1])
        elif version := _binary_version(engine, path):
            versions.add(version)
        else:
            report.notes.append("Could not determine the installed version.")
    report.version = ", ".join(sorted(versions)) or None
    report.healthy = bool(versions) and not report.notes
    attached = splash and any(not model.engine_config.get("managed", False) for model in models)
    install = Installation(report, binary=binary, action_blocked=attached, running_from=active)
    if attached:
        report.notes.append("Catalog attaches to a separately managed Splash service.")
    if len(roots) == 1:
        install.path = next(iter(roots))
    link = lib / ("splash-current" if splash else "llama-current")
    if report.healthy and install.path == link and link.is_symlink() and link.resolve().parent == lib.resolve():
        install.current_link = link
        updater = home / SPLASH_UPDATER
        if splash and updater.is_file() and _splash_launchable(link) and _splash_version(link) == report.version:
            install.updater = updater
    if (
        not splash and report.healthy and configured == {default}
        and all(
            not model.engine_config.get("server_bin")
            and (not model.engine_config.get(key) or _configured(model, key, default, home) == link / binary)
            for model in models
        )
        and default.parent.name == "llama-b12631" and not os.path.lexists(link)
    ):
        install.current_link = link
    current = _version_key(next(iter(versions))) if len(versions) == 1 else None
    candidates: list[tuple[tuple[int, ...], Path]] = []
    seen: set[tuple[int, int]] = set()
    siblings = _directories(lib)
    for root in siblings:
        match = pattern.fullmatch(root.name)
        if not match or root.resolve() in active:
            continue
        version = _version_key(match[1])
        older = version is not None and current is not None and version < current
        size = _size_gib(root, seen)
        report.siblings.append(Residue(name=root.name, size_gib=size, older=older))
        if older:
            report.reclaimable_gib += size
        if version is not None and current is not None and version > current and not attached:
            verified = _splash_launchable(root) if splash else _binary_version(engine, root / binary) == match[1]
            if verified:
                candidates.append((version, root))
    report.reclaimable_gib = round(report.reclaimable_gib, 3)
    if report.reclaimable_gib:
        report.tips.append("Older sibling builds may be reclaimable after checking legacy service references.")
    # Only switch a named current link on the same installation tree.
    if (
        report.healthy and candidates and install.path is not None and install.path.is_symlink()
        and install.path.parent == lib and install.path.name == ("splash-current" if splash else "llama-current")
        and install.path.resolve() in siblings
    ):
        install.candidate = max(candidates)[1]
    return install


def _venv(engine: str, models: list[ModelSpec], home: Path) -> Installation:
    audio_python = home / ".local/share/tarmac/audio-venv/bin/python"
    fallback = Path(sys.executable)
    defaults = {
        "ocr": fallback, "qwen3_tts": audio_python,
        "faster_whisper": audio_python if audio_python.is_file() else fallback,
    }
    paths = {_configured(model, "python_executable", defaults[engine], home) for model in models or [None]}
    packages = PACKAGES[engine]
    report = EngineHealth(engine=engine)
    for python in sorted(paths):
        if not _executable(python):
            report.notes.append("Configured Python runtime is missing or not executable.")
            continue
        versions = _package_versions(python, packages)
        for name, value in versions.items():
            previous = report.versions.get(name)
            report.versions[name] = f"{previous}, {value}" if previous and previous != value else value
        if missing := packages.keys() - versions.keys():
            report.notes.append(f"Missing package metadata: {', '.join(sorted(missing))}.")
    report.version = ", ".join(f"{name} {value}" for name, value in report.versions.items()) or None
    report.healthy = not report.notes
    python = next(iter(paths)) if len(paths) == 1 else None
    return Installation(report, path=python, dependencies=packages, running_from=paths)


def _package_versions(python: Path, packages: dict[str, str]) -> dict[str, str]:
    output = _run([str(python), "-I", "-B", "-c", PYTHON_VERSIONS, *packages]) or ""
    return parse_package_versions(output, packages)


def _official_comfy_origin(origin: str | None) -> bool:
    if origin is None:
        return False
    url = urlsplit(origin)
    return (
        url.scheme == "https" and url.netloc == "github.com" and not url.query and not url.fragment
        and url.path.removesuffix(".git").casefold() in {"/comfy-org/comfyui", "/comfyanonymous/comfyui"}
    )


def _comfy(models: list[ModelSpec], home: Path) -> Installation:
    report = EngineHealth(engine="comfyui")
    paths = set()
    for model in models or [None]:
        repo = _configured(model, "installation", home / "AI/ComfyUI", home)
        paths.add(repo)
        extra = _configured(model, "extra_model_paths", repo / "extra_model_paths.yaml", home)
        if not extra.is_file():
            report.notes.append("Missing extra_model_paths.yaml.")
        if not _executable(repo / ".venv/bin/python"):
            report.notes.append("Configured ComfyUI environment is missing or not executable.")
    revisions = []
    clean = []
    for repo in sorted(paths):
        sha = _git(repo, "rev-parse", "--short", "HEAD") or ""
        committed = _git(repo, "show", "-s", "--format=%cs", "HEAD") or ""
        revisions.append(parse_git_version(sha, committed))
        status = _git(repo, "status", "--porcelain")
        clean.append(status == "" if status is not None else None)
    report.version = ", ".join(sorted({sha for sha, _ in revisions if sha})) or None
    dates = [day for _, day in revisions if day is not None]
    report.commit_date = min(dates) if dates else None
    report.clean = None if None in clean else all(clean)
    report.healthy = all(sha for sha, _ in revisions) and not report.notes
    if not all(sha for sha, _ in revisions):
        report.notes.append("Could not read the installed Git revision.")
    if report.clean is False:
        report.notes.append("Git worktree has uncommitted changes.")
    if report.commit_date is not None and (date.today() - report.commit_date).days > 30:
        report.tips.append("Installed ComfyUI commit is over 30 days old. Check upstream before upgrading.")
    return Installation(
        report, path=next(iter(paths)) if len(paths) == 1 else None,
        running_from={repo / ".venv/bin/python" for repo in paths},
    )


def _probe(
    engine: str, models: list[ModelSpec], config: TarmacConfig, home: Path, ssd_mounted: bool,
) -> Installation:
    external = config.storage.external_root
    if engine in {"llama_cpp", "splash"}:
        return _binary_install(engine, models, home)
    if engine in PACKAGES and engine != "h3metal":
        install = _venv(engine, models, home)
        if engine == "ocr" and (not ssd_mounted or not (config.storage.models_root / "OCR/GLM-OCR").is_dir()):
            install.health.notes.append("Default GLM-OCR model directory unavailable.")
            if not models:
                install.health.healthy = False
        return install
    if engine == "comfyui":
        return _comfy(models, home)
    report = EngineHealth(engine=engine)
    if engine in {"h3capp", "strata"}:
        app = "H3cApp" if engine == "h3capp" else "Strata"
        try:
            report.version = parse_bundle_version(Path(f"/Applications/{app}.app/Contents/Info.plist").read_bytes())
        except OSError:
            report.notes.append(f"{app}.app Info.plist unavailable.")
        if engine == "h3capp":
            imported = external / "AI/H3cApp/Imported"
            if not ssd_mounted or not imported.is_dir():
                report.notes.append("H3cApp Imported directory unavailable on the external SSD.")
            else:
                report.notes.append(f"H3cApp Imported contains {len(_directories(imported))} model directories.")
        else:
            builds = _directories(home / ".local/share/strata/local-builds")
            if builds:
                report.notes.append("Local builds: " + ", ".join(build.name for build in builds))
        report.healthy = bool(report.version) and (
            engine != "h3capp" or (ssd_mounted and imported.is_dir())
        )
    else:
        default = home / (".omlx/bin/omlx" if engine == "omlx" else ".local/bin/h3metal")
        paths = {_configured(model, "executable", default, home) for model in models or [None]}
        versions = []
        for path in sorted(paths):
            version = _binary_version(engine, path)
            if version is None:
                report.notes.append("Configured executable unavailable or version probe did not return a version.")
            else:
                versions.append(version)
        report.version = ", ".join(sorted(set(versions))) or None
        report.healthy = bool(versions) and not report.notes
        if engine == "h3metal" and ssd_mounted:
            state = external / "AI/h3metal/state"
            python = state.parent / "venv/bin/python"
            versions = _package_versions(python, PACKAGES[engine]) if _executable(python) else {}
            if versions:
                report.versions = versions
                known_executables = {home / ".local/bin/h3metal", python.with_name("h3metal")}
                indexed = _run([str(python), "-I", "-B", "-c", PUBLIC_INDEX_PROBE, engine]) == "index"
                if indexed and paths <= known_executables and report.version == versions[engine]:
                    install = Installation(report, path=python, dependencies=PACKAGES[engine], running_from={python})
                else:
                    install = Installation(report, running_from={python})
                    if not indexed:
                        report.notes.append("H3Metal is installed from a local or direct-source distribution.")
            else:
                install = Installation(report)
            converted = state / "model"
            if (state / "checkpoint").is_dir() and all(
                (converted / name).is_file() for name in ("dit.h3m", "te.h3m", "vae.h3m")
            ):
                report.reclaimable_gib = _size_gib(state / "checkpoint")
                report.tips.append(
                    f"Converted H3 model present; raw checkpoint occupies {report.reclaimable_gib:g} GiB. "
                    "Keep it if reconversion or another workflow needs it.",
                )
            search_paths = {converted, *(model.path for model in models)}
            if any(any(path.is_file() for path in directory.glob("dit-pdmd*")) for directory in search_paths):
                report.notes.append("Converted PDMD found; supports 2–4 step generation.")
            else:
                report.tips.append("PDMD is not converted in the model directory. A compatible PDMD conversion enables 2–4 steps.")
            return install
    if not report.version and not report.notes:
        report.notes.append("Could not determine the installed version.")
    return Installation(report)


def _release_asset(data: object, engine: str) -> ReleaseAsset | None:
    if not isinstance(data, dict) or data.get("draft"):
        return None
    tag = parse_remote_version(data, "tag_name")
    if tag is None:
        return None
    version = tag.removeprefix("v")
    if engine == "llama_cpp" and LLAMA_DIR.fullmatch(f"llama-{tag}"):
        repo = "ggml-org/llama.cpp"
        names = (f"llama-{tag}-bin-macos-arm64.tar.gz", f"llama-{tag}-bin-macos-arm64.zip")
    elif engine == "splash" and not data.get("prerelease") and re.fullmatch(r"1\.\d+\.\d+", version):
        if tuple(map(int, version.split("."))) < (1, 4, 0):
            return None
        repo = "incoai/splash"
        names = (f"splash-{version}-arm64-macos26.tar.gz",)
    else:
        return None
    assets = data.get("assets")
    if not isinstance(assets, list):
        return None
    for name in names:
        url = f"https://github.com/{repo}/releases/download/{tag}/{name}"
        for asset in assets:
            if not isinstance(asset, dict) or asset.get("name") != name or asset.get("browser_download_url") != url:
                continue
            size = asset.get("size")
            digest = asset.get("digest")
            if type(size) is int and size > 0 and isinstance(digest, str) and re.fullmatch(r"sha256:[0-9a-f]{64}", digest):
                asset_id = asset.get("id")
                api_url = (
                    f"https://api.github.com/repos/{repo}/releases/assets/{asset_id}"
                    if type(asset_id) is int and asset_id > 0 else None
                )
                return ReleaseAsset(version, name, url, size, digest.removeprefix("sha256:"), api_url)
    return None


async def _remote(installs: list[Installation]) -> None:
    async def fetch(client: httpx.AsyncClient, name: str) -> tuple[str, tuple[str | None, ReleaseAsset | None]]:
        url, source = REMOTE_APIS[name]
        try:
            async with asyncio.timeout(8):
                result = await client.get(url)
                result.raise_for_status()
                data = result.json()
                version = parse_remote_version(data, source)
                asset = _release_asset(data, name)
                if name == "llama_cpp" and asset is None:
                    # The stable API entry may only point to a nightly tag and contain no binaries.
                    response = await client.get(LLAMA_RELEASES)
                    response.raise_for_status()
                    releases = response.json()
                    if isinstance(releases, list):
                        candidates = [asset for row in releases if (asset := _release_asset(row, name))]
                        asset = max(candidates, key=lambda item: int(item.version[1:]), default=None)
                return name, (asset.version if asset else version, asset)
        except (httpx.HTTPError, TimeoutError, ValueError):
            return name, (None, None)

    checks = {
        install.health.engine: tuple(
            name for name in dict.fromkeys((install.health.engine, *install.dependencies)) if name in REMOTE_APIS
            and (name != "h3metal" or name in install.dependencies)
        ) for install in installs
    }
    names = set().union(*checks.values())
    if not names:
        return
    versions: dict[str, tuple[str | None, ReleaseAsset | None]] = {}
    async with httpx.AsyncClient(timeout=5, follow_redirects=True, trust_env=False) as client:
        versions = dict(await asyncio.gather(*(fetch(client, name) for name in names)))
    for install in installs:
        for name in checks[install.health.engine]:
            version, asset = versions[name]
            if version:
                install.health.remote_versions[name] = version
                if asset:
                    install.release = asset
            else:
                install.health.notes.append(f"remote_check_error: {name}")


def _inventory(engine: str, config: TarmacConfig, catalog: ModelCatalog, home: Path, mounted: bool) -> Installation:
    try:
        return _probe(engine, [model for model in catalog.models if model.engine == engine], config, home, mounted)
    except (OSError, RuntimeError, ValueError):
        # Paths and exception text can contain installation configuration.
        return Installation(EngineHealth(engine=engine, notes=["Read-only engine probe could not complete."]))


def _model_health(
    config: TarmacConfig, model: ModelSpec, volume: VolumeStatus, catalog: ModelCatalog | None = None,
) -> ModelHealth:
    if model.engine == "auto_route":
        catalog_by_id = {item.id: item for item in catalog.models} if catalog is not None else None
        notes = validate_auto_route_config(model, catalog_by_id)
        return ModelHealth(model_id=model.id, engine=model.engine, path_exists=not notes, notes=notes)

    path_exists = (not model.requires_external_ssd or volume.mounted) and model.path.expanduser().exists()
    result = ModelHealth(model_id=model.id, engine=model.engine, path_exists=path_exists)
    if not path_exists:
        result.notes.append("Model path unavailable.")
    if model.engine not in ENGINES and model.engine != "laya_mlx":
        result.notes.append("No built-in doctor probe for this engine.")
    for key in ("model_file", "mmproj_file", "draft_model_file", "prepared_model_path"):
        if key not in model.engine_config:
            continue
        path = _configured(model, key, model.path, Path.home())
        if path_exists and not (model.path / path).exists():
            result.notes.append(f"Configured {key} unavailable.")
    if "server_bin" in model.engine_config and model.engine_config["server_bin"] is not None:
        raw_bin = model.engine_config["server_bin"]
        bin_path = _configured(model, "server_bin", Path(), Path.home()) if isinstance(raw_bin, str) else None
        if bin_path is None or not _executable(bin_path):
            result.notes.append("Configured server_bin unavailable or not executable.")
    limit = {
        ResidencyTier.MICRO: config.memory.micro_budget_gb,
        ResidencyTier.WARM: config.memory.soft_budget_gb,
        ResidencyTier.EXCLUSIVE: config.memory.hard_budget_gb,
    }[model.tier]
    if model.est_ram_gb > limit:
        result.notes.append(f"{model.tier} estimate {model.est_ram_gb:g} GiB exceeds {limit:g} GiB tier budget.")
    if limit != config.memory.hard_budget_gb and model.est_ram_gb > config.memory.hard_budget_gb:
        result.notes.append(f"Estimate exceeds the global {config.memory.hard_budget_gb:g} GiB hard budget.")
    return result


def _legacy(home: Path, catalog: ModelCatalog, port: int) -> list[str]:
    try:
        grouped: dict[str, dict[str, None]] = {}
        for entry in plan_migration(home, catalog, port):
            grouped.setdefault(entry.target, {}).update(dict.fromkeys(entry.notes))
        return [f"{target}: {' '.join(notes)}" for target, notes in grouped.items() if notes]
    except (OSError, ValueError, TypeError):
        return ["Some legacy LaunchAgent settings could not be scanned."]


def _volume(config: TarmacConfig) -> VolumeStatus:
    status = VolumeGuard(config.storage).status()
    message = "Volume ready" if status.healthy else (
        "External SSD has insufficient free space" if status.mounted else "External SSD unavailable"
    )
    return status.model_copy(update={"message": message})


async def run_doctor(
    config: TarmacConfig, catalog: ModelCatalog, *, check_remote: bool = False, home: Path | None = None,
) -> DoctorReport:
    home = home if home is not None else Path.home()
    volume = await asyncio.to_thread(_volume, config)
    results, legacy, client_sync = await asyncio.gather(
        asyncio.gather(*(asyncio.to_thread(_inventory, name, config, catalog, home, volume.mounted)
                         for name in ENGINES)),
        asyncio.to_thread(_legacy, home, catalog, config.server.port),
        asyncio.to_thread(
            verify_client_sync_consistency,
            home,
            catalog,
            expected_base_url=f"http://{config.server.host}:{config.server.port}/v1",
            check_engine_configs=True,
        ),
    )
    if check_remote:
        await _remote(results)
    try:
        build_subprocess_env(config.storage)
    except (VolumeUnavailableError, OSError, RuntimeError):
        isolated = False
    else:
        isolated = True
    tips = [] if isolated else ["External SSD cache and output isolation could not be verified."]
    return DoctorReport(
        engines=[item.health for item in results],
        models=[_model_health(config, model, volume, catalog) for model in catalog.models],
        volume=volume, caches_isolated=isolated, tips=tips, legacy_warnings=legacy,
        client_sync=client_sync,
    )


def _git_ready(repo: Path) -> bool:
    return (
        (repo / ".git").is_dir()
        and _git(repo, "rev-parse", "--show-toplevel") == str(repo.resolve())
        and _git(repo, "status", "--porcelain", "--untracked-files=all") == ""
        and _official_comfy_origin(_git(repo, "remote", "get-url", "origin"))
        and (_git(repo, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}") or "").startswith("origin/")
    )


def _protected_roots(config: TarmacConfig, catalog: ModelCatalog, home: Path) -> tuple[Path, ...]:
    return (home / "Library/LaunchAgents", config.storage.models_root, *(model.path for model in catalog.models))


def _trusted_path(path: Path, protected: tuple[Path, ...], *, include_descendants: bool = False) -> bool:
    resolved = path.resolve()
    return not any(part.casefold().endswith(".app") for part in (*path.parts, *resolved.parts)) and not any(
        path.absolute().is_relative_to(root.absolute()) or resolved.is_relative_to(root.resolve())
        or (include_descendants and root.resolve().is_relative_to(resolved))
        for root in protected
    )


def _venv_root(python: Path) -> Path:
    return python.parent.parent.resolve()


def _git_collision(repo: Path, relative: str) -> bool:
    destination = repo / relative
    return destination.exists() or destination.is_symlink() or any(
        parent.is_relative_to(repo) and parent != repo and (
            parent.is_symlink() or (parent.exists() and not parent.is_dir())
        )
        for parent in destination.parents
    )


def _pip_ready(python: Path) -> bool:
    root = _venv_root(python)
    return (
        python.name in {"python", "python3"} and python.parent.name == "bin"
        and (root / "pyvenv.cfg").is_file() and root != Path(sys.prefix).resolve()
    )


def _release_plan(install: Installation, protected: tuple[Path, ...]) -> UpgradePlan | None:
    engine = install.health.engine
    link = install.current_link
    if link is None or not _trusted_path(link, protected) or link.parent.resolve() != link.parent:
        return None
    splash = engine == "splash"
    prefix = "splash" if splash else "llama"
    if splash and (install.updater is None or not _trusted_path(install.updater, protected) or install.updater.is_symlink()):
        return None
    if not splash and (platform.system(), platform.machine()) != ("Darwin", "arm64"):
        return None
    current = install.health.version
    release = install.release
    target = release.version if release else None
    old_key = _version_key(current or "")
    next_key = _version_key(target or "")
    availability = None
    if not release or old_key is None or next_key is None:
        availability = "check_remote"
    elif next_key <= old_key:
        availability = "current"
    else:
        destination = link.with_name(f"{prefix}-{target}")
        if destination.is_symlink() or not _trusted_path(destination, protected, include_descendants=True):
            availability = "unavailable"
    resolved = link.resolve()
    pattern = SPLASH_DIR if splash else LLAMA_DIR
    if link.is_symlink() and (resolved.parent != link.parent or not pattern.fullmatch(resolved.name)):
        return None
    link_text = f'"$HOME/.local/lib/{link.name}"'
    rollback = f"ln -sfn {resolved.name} {link_text}" if link.is_symlink() else f"rm {link_text}"
    return UpgradePlan(
        engine=engine, current_version=current, target_version=target, requires_eviction=True,
        strategy="script_updater" if splash else "github_release", availability=availability,
        safe_auto_apply=availability is None,
        backup_note=(
            "Keep the previous Splash runtime. The installed updater verifies the archive and can restart the registered service."
            if splash else
            "Keep the previous llama.cpp build. The official arm64 archive is verified before switching the current link."
        ),
        commands=(
            ['python3 "$HOME/.local/share/splash-qwen/splash-update.py" apply --expected "$RELEASE_VERSION" --archive "$VERIFIED_ARCHIVE"']
            if splash else [f"Verify {prefix} archive SHA-256 and atomically switch {link.name}."]
        ),
        post_checks=[f"readlink {link_text}" if splash else f"{link_text}/llama-server --version"],
        rollback_commands=[rollback],
    )


def _plan(install: Installation, home: Path, protected: tuple[Path, ...]) -> UpgradePlan:
    health = install.health
    engine = health.engine
    version = health.version
    remote = health.remote_versions
    base = {"engine": engine, "current_version": version, "requires_eviction": True}
    if engine in {"h3capp", "strata"}:
        return UpgradePlan(
            **base, target_version=None, strategy="app_manual", safe_auto_apply=False,
            backup_note="Update the application manually using its UI or an official DMG. Retain the existing application for rollback.",
        )
    path = install.path
    trusted = path is not None and _trusted_path(path, protected)
    release_plan = _release_plan(install, protected)
    if release_plan and (release_plan.safe_auto_apply or install.candidate is None or install.action_blocked):
        return release_plan
    if (
        trusted and path is not None and not install.action_blocked and (candidate := install.candidate)
        and _trusted_path(candidate, protected)
    ):
        target = candidate.name.split("-", 1)[1]
        relative = str(path.relative_to(home))
        link = f'"$HOME/{relative}"'
        previous = path.resolve().name
        post = f'test -x {link}/{install.binary}'
        if engine == "llama_cpp":
            post = f'{link}/{install.binary} --version'
        else:
            post += f' && test -x {link}/python/bin/python3 && test -f {link}/server/server.py'
        return UpgradePlan(
            **base, target_version=target, strategy="symlink_switch", safe_auto_apply=True,
            backup_note=f"Keep both sibling builds. The current link resolves to {previous}.",
            commands=[f'ln -sfn {candidate.name} {link}'],
            post_checks=[post], rollback_commands=[f'ln -sfn {previous} {link}'],
        )
    if (
        trusted and path is not None and engine == "comfyui" and health.healthy and health.clean
        and _trusted_path(path, protected, include_descendants=True) and _git_ready(path)
        and (old_sha := _git(path, "rev-parse", "HEAD")) and SHA.fullmatch(old_sha)
    ):
        return UpgradePlan(
            **base, target_version=remote.get(engine), strategy="git_pull", safe_auto_apply=True,
            backup_note='Set COMFYUI_DIR to the configured checkout. Keep its current revision for rollback. '
                        'The update verifies the tracked branch tip and checks for ignored-file collisions '
                        'before fast-forwarding. The remote tag is informational.',
            commands=[
                'git -C "$COMFYUI_DIR" fetch --no-recurse-submodules origin',
                'git -C "$COMFYUI_DIR" pull --ff-only --no-recurse-submodules . "$VERIFIED_UPSTREAM_SHA"',
            ],
            post_checks=['git -C "$COMFYUI_DIR" rev-parse --short HEAD', 'git -C "$COMFYUI_DIR" status --porcelain'],
            rollback_commands=[f'git -C "$COMFYUI_DIR" reset --hard {old_sha}'],
        )
    if (
        trusted and path is not None and engine in {"faster_whisper", "qwen3_tts", "h3metal"}
        and health.healthy and _pip_ready(path) and _trusted_path(_venv_root(path), protected, include_descendants=True)
    ):
        old = health.versions
        targets = {pkg: remote[pkg] for pkg in old if pkg in remote}
        packages = " ".join(f"{pkg}=={targets[pkg].removeprefix('v')}" if pkg in targets else pkg for pkg in old)
        pins = " ".join(f"{pkg}=={version}" for pkg, version in old.items())
        imports = ", ".join(install.dependencies.values())
        prefix = 'uv pip install --python "$VENV_PYTHON" --no-deps'
        availability = None
        if engine == "h3metal":
            prefix += " --default-index https://pypi.org/simple"
            if engine not in targets:
                availability = "check_remote"
            else:
                installed_key = _version_key(old[engine])
                release_key = _version_key(targets[engine])
                if targets[engine] == old[engine] or (installed_key and release_key and release_key <= installed_key):
                    availability = "current"
        return UpgradePlan(
            **base, target_version=", ".join(f"{pkg} {target}" for pkg, target in targets.items()) or None,
            strategy="pip_venv", safe_auto_apply=availability is None, availability=availability,
            backup_note="Set VENV_PYTHON to the configured interpreter. Use the validated SSD cache. "
                        "Current versions are recorded below; keep their distributions available for rollback.",
            commands=[f"{prefix} --upgrade {packages}"],
            post_checks=[f'"$VENV_PYTHON" -I -B -c "import {imports}"',
                         'uv pip check --python "$VENV_PYTHON"'],
            rollback_commands=[f"{prefix} {pins}"],
        )
    reason = "Installation requires a manual update."
    if engine in {"llama_cpp", "splash"}:
        reason = "An owned current symlink and a verified newer sibling build are required for automatic switching."
        if install.action_blocked:
            reason = "Splash is attached to a separately managed service. Update it through that service's own workflow."
    elif engine == "comfyui":
        reason = "A clean, configured ComfyUI clone tracking the official origin is required for automatic updates."
    elif engine in PACKAGES:
        reason = "Use the owner of this runtime to update its packages. Automatic updates require a supported engine and an eligible venv."
    return UpgradePlan(
        **base, target_version=remote.get(engine), strategy="manual", safe_auto_apply=False, backup_note=reason,
    )


def _select(engine: str | None) -> tuple[str, ...]:
    if engine is None:
        return ENGINES
    if engine not in ENGINES:
        raise UpgradeError("Unknown engine. Use an engine shown by tarmac upgrade.")
    return (engine,)


async def plan_upgrades(
    config: TarmacConfig, catalog: ModelCatalog, *, engine_name: str | None = None,
    check_remote: bool = False, home: Path | None = None,
) -> list[UpgradePlan]:
    home = home if home is not None else Path.home()
    mounted = (await asyncio.to_thread(_volume, config)).mounted
    installs = await asyncio.gather(*(
        asyncio.to_thread(_inventory, name, config, catalog, home, mounted) for name in _select(engine_name)
    ))
    if check_remote:
        await _remote(installs)
    protected = _protected_roots(config, catalog, home)
    return await asyncio.gather(*(asyncio.to_thread(_plan, item, home, protected) for item in installs))


async def plan_upgrade(
    engine_name: str, config: TarmacConfig, catalog: ModelCatalog, *,
    check_remote: bool = False, home: Path | None = None,
) -> UpgradePlan:
    plan, = await plan_upgrades(config, catalog, engine_name=engine_name, check_remote=check_remote, home=home)
    return plan


def _switch(link: Path, target: Path) -> None:
    with TemporaryDirectory(dir=link.parent, prefix=".tarmac-link-") as staging:
        replacement = Path(staging) / "current"
        replacement.symlink_to(target)
        replacement.replace(link)


def _version_after_switch(engine: str, install: Installation) -> str | None:
    assert install.path is not None and install.binary is not None
    path = install.path / install.binary
    if engine == "splash":
        match = SPLASH_DIR.fullmatch(install.path.resolve().name)
        return match[1] if match and _splash_launchable(install.path) else None
    return _binary_version(engine, path, timeout=RELEASE_VERSION_TIMEOUT)


def _uv(args: list[str], env: dict[str, str]) -> str | None:
    return _run(["uv", "pip", *args], env=env, timeout=120)


def _release_chunks(client: httpx.Client, response: httpx.Response, size: int) -> Iterator[bytes]:
    if response.status_code != 206:
        yield from response.iter_bytes(chunk_size=RELEASE_BLOCK_SIZE)
        return

    def read_part(part: httpx.Response, start: int, end: int) -> bytes:
        part.raise_for_status()
        if part.status_code != 206 or part.headers.get("content-range") != f"bytes {start}-{end}/{size}":
            raise UpgradeError("GitHub returned an unexpected release byte range.")
        data = part.read()
        if len(data) != end - start + 1:
            raise UpgradeError("GitHub returned an incomplete release byte range.")
        return data

    def fetch_part(start: int) -> bytes:
        end = min(start + RELEASE_BLOCK_SIZE, size) - 1
        headers = {"Range": f"bytes={start}-{end}"}
        try:
            with client.stream("GET", response.url, headers=headers) as part:
                return read_part(part, start, end)
        except httpx.TransportError:
            # Retry this range independently of blocks already checked and written.
            with client.stream("GET", response.url, headers=headers) as part:
                return read_part(part, start, end)

    yield read_part(response, 0, min(RELEASE_BLOCK_SIZE, size) - 1)
    # Limit the number of in-flight ranges and hash the blocks in their file order.
    with ThreadPoolExecutor(max_workers=RELEASE_WORKERS) as executor:
        for starts in batched(range(RELEASE_BLOCK_SIZE, size, RELEASE_BLOCK_SIZE), RELEASE_WORKERS):
            yield from executor.map(fetch_part, starts)


def _download_release(asset: ReleaseAsset, path: Path) -> None:
    digest = hashlib.sha256()
    received = 0
    # The official binary API also works when the GitHub web host is unreachable.
    url = asset.api_url or asset.url
    headers = {"Accept": "application/octet-stream"} if asset.api_url else {}
    if asset.api_url and asset.size > RELEASE_BLOCK_SIZE:
        headers["Range"] = f"bytes=0-{RELEASE_BLOCK_SIZE - 1}"
    try:
        with (
            httpx.Client(timeout=30, follow_redirects=True, trust_env=False) as client,
            client.stream("GET", url, headers=headers) as response,
        ):
            response.raise_for_status()
            with path.open("xb") as stream:
                for block in _release_chunks(client, response, asset.size):
                    received += len(block)
                    if received > asset.size:
                        raise UpgradeError("Release archive exceeds the official size.")
                    digest.update(block)
                    stream.write(block)
    except httpx.HTTPError:
        raise UpgradeError("Direct download of the official release failed.") from None
    if received != asset.size or digest.hexdigest() != asset.sha256:
        raise UpgradeError("Release archive size or SHA-256 did not match GitHub.")


def _extract_llama(archive: Path, destination: Path) -> Path:
    destination.mkdir()
    try:
        if archive.name.endswith(".zip"):
            with ZipFile(archive) as bundle:
                for member in bundle.infolist():
                    path = destination / member.filename
                    mode = member.external_attr >> 16
                    if not path.resolve().is_relative_to(destination) or stat.S_ISLNK(mode):
                        raise UpgradeError("Release archive contains an unsafe path or link.")
                    extracted = Path(bundle.extract(member, destination))
                    if mode & 0o111:
                        extracted.chmod(0o755)
        else:
            with tarfile.open(archive, "r:gz") as bundle:
                bundle.extractall(destination, filter="data")
    except (tarfile.TarError, BadZipFile, EOFError, ValueError):
        raise UpgradeError("Release archive could not be safely extracted.") from None
    if _executable(destination / "llama-server"):
        return destination
    candidates = [path for path in _directories(destination) if _executable(path / "llama-server")]
    if len(candidates) != 1:
        raise UpgradeError("Release archive does not contain a unique llama-server executable.")
    return candidates[0]


def _splash_call(updater: Path, action: str, running: bool, args: list[str], env: dict[str, str]) -> bool:
    return _run([
        sys.executable, "-I", "-B", "-m", "tarmac.core.splash_upgrade", action, str(updater),
        "running" if running else "stopped", *args,
    ], env=env, timeout=1350) is not None


def _read_history(path: Path) -> list[UpgradeRecord]:
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    except FileNotFoundError:
        return []
    except OSError:
        raise UpgradeError("Could not read upgrade history.") from None
    with os.fdopen(fd, encoding="utf-8") as stream:
        try:
            if not stat.S_ISREG(os.fstat(stream.fileno()).st_mode):
                raise ValueError("History is not a regular file")
            rows = json.load(stream)
            if not isinstance(rows, list):
                raise TypeError("History is not a list")
            return [UpgradeRecord.model_validate(row) for row in rows]
        except (ValueError, OSError, TypeError):
            raise UpgradeError("Could not read upgrade history.") from None


def recent_upgrade_history(config: TarmacConfig, catalog: ModelCatalog) -> list[UpgradeRecord]:
    path = config.database.path.parent / DEFAULT_HISTORY.name
    if not _trusted_path(path, _protected_roots(config, catalog, Path.home())):
        raise UpgradeError("Upgrade history must be outside protected model and application directories.")
    return _read_history(path)[-30:][::-1]


@contextmanager
def _history(path: Path) -> Iterator[list[UpgradeRecord]]:
    path.parent.mkdir(parents=True, exist_ok=True)
    lock_path = path.with_suffix(path.suffix + ".lock")
    fd = os.open(lock_path, os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, "r+") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise UpgradeError("Another Tarmac upgrade is in progress.") from None
        yield _read_history(path)


def _save_history(path: Path, records: list[UpgradeRecord]) -> None:
    with NamedTemporaryFile(mode="w", dir=path.parent, encoding="utf-8", delete=False) as stream:
        temporary = Path(stream.name)
        try:
            json.dump([item.model_dump(mode="json") for item in records], stream, indent=2)
            stream.write("\n")
            stream.flush()
            os.fsync(stream.fileno())
            temporary.replace(path)
        finally:
            temporary.unlink(missing_ok=True)


def _pip_verify(install: Installation, env: dict[str, str]) -> dict[str, str]:
    assert install.path is not None
    python = str(install.path)
    imports = f"import {', '.join(install.dependencies.values())}\n"
    output = _run(
        [python, "-I", "-B", "-c", imports + PYTHON_VERSIONS, *install.dependencies], timeout=30, env=env,
    )
    versions = parse_package_versions(output.strip().splitlines()[-1], install.dependencies) if output else {}
    if versions.keys() != install.dependencies.keys() or _uv(["check", "--python", python], env) is None:
        raise UpgradeError("Version, import, or dependency verification failed.")
    return versions


def _mutate(
    plan: UpgradePlan, install: Installation, env: dict[str, str], history_path: Path,
    records: list[UpgradeRecord],
) -> UpgradeRecord:
    path = install.path
    assert path is not None
    engine = plan.engine
    strategy = plan.strategy
    previous = plan.current_version
    mutation_attempted = False
    if strategy == "symlink_switch":
        assert install.candidate is not None
        if not path.is_symlink() or path.resolve() not in install.running_from:
            raise UpgradeError("Current engine link changed since probing.")
        old_target = path.readlink()

        def update() -> str:
            nonlocal mutation_attempted
            assert install.candidate is not None
            mutation_attempted = True
            _switch(path, Path(install.candidate.name))
            version = _version_after_switch(engine, install)
            if version is None or version != plan.target_version:
                raise UpgradeError("New sibling build failed its version or executable check.")
            return version

        def rollback() -> bool:
            _switch(path, old_target)
            return _version_after_switch(engine, install) == previous

    elif strategy in {"github_release", "script_updater"}:
        link, asset = install.current_link, install.release
        assert link is not None and asset is not None
        is_splash = strategy == "script_updater"
        target = link.with_name(f"{'splash' if is_splash else 'llama'}-{asset.version}")
        old_root = path.resolve()
        old_target = link.readlink() if link.is_symlink() else None
        switch_probe = Installation(install.health, path=link, binary=install.binary)

        def unchanged() -> bool:
            if old_target is None:
                return not os.path.lexists(link) and _binary_version(engine, path / "llama-server") == previous
            return link.is_symlink() and link.readlink() == old_target and link.resolve() == old_root

        def splash_restored() -> bool:
            return link.is_symlink() and link.resolve() == old_root and _splash_version(link) == previous

        def verified() -> bool:
            return link.is_symlink() and link.resolve() == target and (
                _splash_version(link) == asset.version and _splash_launchable(link) if is_splash
                else _version_after_switch(engine, switch_probe) == asset.version
            )

        running = False
        published: os.stat_result | None = None

        def update() -> str:
            nonlocal mutation_attempted, running, published
            if old_root not in install.running_from or not unchanged():
                raise UpgradeError("Current engine installation changed since probing.")
            if is_splash:
                try:
                    running = _splash_running()
                except (OSError, subprocess.SubprocessError):
                    raise UpgradeError("The installed Splash service must be registered before using its updater.") from None
            with TemporaryDirectory(dir=env["TMPDIR"], prefix="tarmac-release-") as scratch:
                archive = Path(scratch) / asset.name
                _download_release(asset, archive)
                if not unchanged():
                    raise UpgradeError("Current engine installation changed during the download.")
                if is_splash:
                    assert install.updater is not None
                    if target.is_symlink():
                        raise UpgradeError("The release directory became a symbolic link during the download.")
                    mutation_attempted = True
                    if not _splash_call(install.updater, "apply", running, [
                        "--expected", asset.version, "--archive", str(archive),
                    ], env):
                        raise UpgradeError("Splash updater failed or its service did not become ready.")
                else:
                    if os.path.lexists(target):
                        raise UpgradeError("The release directory already exists. Check the existing build before retrying.")
                    with TemporaryDirectory(dir=link.parent, prefix=".tarmac-release-") as staging:
                        release_root = _extract_llama(archive, Path(staging) / "unpacked")
                        if _binary_version(
                            engine, release_root / "llama-server", timeout=RELEASE_VERSION_TIMEOUT,
                        ) != asset.version:
                            raise UpgradeError("Downloaded llama-server did not report the expected build.")
                        if not unchanged() or os.path.lexists(target):
                            raise UpgradeError("The installation changed while validating the new build.")
                        published = release_root.stat()
                        release_root.rename(target)
                    mutation_attempted = True
                    _switch(link, Path(target.name))
                if not verified():
                    raise UpgradeError("The updated current link failed its version or executable check.")
            return asset.version

        def rollback() -> bool:
            if is_splash:
                assert install.updater is not None
                if not splash_restored() and (
                    not link.is_symlink() or link.resolve() != target
                    or not _splash_call(install.updater, "restore", running, [str(old_root), str(target)], env)
                ):
                    return False
                return splash_restored() and _splash_call(
                    install.updater, "verify", running, [], env,
                )
            if not unchanged():
                if not link.is_symlink() or link.resolve() != target:
                    return False
                if old_target is None:
                    link.unlink()
                else:
                    _switch(link, old_target)
            restored = unchanged() and _binary_version(engine, old_root / "llama-server") == previous
            if restored and published is not None:
                try:
                    # Only remove this attempt's directory after verifying the previous build.
                    if os.path.samestat(published, target.lstat()):
                        shutil.rmtree(target)
                except FileNotFoundError:
                    logger.debug("The rolled-back llama.cpp build was already removed.")
                except OSError:
                    logger.warning("Could not remove the rolled-back llama.cpp build %s.", target.name)
            return restored

    elif strategy == "git_pull":
        if not _git_ready(path):
            raise UpgradeError("ComfyUI checkout must remain clean and track the official origin.")
        old_sha = _git(path, "rev-parse", "HEAD")
        if old_sha is None or not SHA.fullmatch(old_sha) or not previous or not old_sha.startswith(previous):
            raise UpgradeError("Could not verify the pre-upgrade Git revision.")
        if not plan.rollback_commands[0].endswith(old_sha):
            raise UpgradeError("Git revision changed since planning.")
        previous = old_sha
        target = ""

        def update() -> str:
            nonlocal mutation_attempted, target
            if _git(path, "fetch", "--no-recurse-submodules", "origin", timeout=90) is None:
                raise UpgradeError("Could not fetch the tracked Git branch.")
            target = _git(path, "rev-parse", "@{upstream}") or ""
            if not SHA.fullmatch(target) or _git(path, "merge-base", "--is-ancestor", old_sha, target) is None:
                raise UpgradeError("Tracked Git branch cannot fast-forward.")
            changes = _git(path, "diff", "--name-status", "--no-renames", "-z", old_sha, target)
            if changes is None:
                raise UpgradeError("Could not inspect incoming Git files.")
            fields = changes.split("\0")[:-1]
            entries = list(zip(fields[::2], fields[1::2], strict=True))
            if any(any(part.casefold().endswith(".app") for part in Path(name).parts) for _, name in entries):
                raise UpgradeError("Incoming Git changes include an application bundle.")
            if any(status == "A" and _git_collision(path, name) for status, name in entries):
                raise UpgradeError("Incoming Git files may overwrite existing local files.")
            if _git(path, "rev-parse", "HEAD") != old_sha or _git(path, "status", "--porcelain") != "":
                raise UpgradeError("Git revision or worktree changed while fetching.")
            mutation_attempted = True
            if _git(path, "pull", "--ff-only", "--no-recurse-submodules", ".", target, timeout=90) is None:
                raise UpgradeError("Git fast-forward pull failed.")
            sha, _ = parse_git_version(_git(path, "rev-parse", "HEAD") or "", "")
            if (
                sha != target or _git(path, "status", "--porcelain", "--untracked-files=all") != ""
            ):
                raise UpgradeError("Git revision or clean worktree verification failed.")
            return target

        def rollback() -> bool:
            if _git(path, "status", "--porcelain", "--untracked-files=all") != "":
                return False
            current = _git(path, "rev-parse", "HEAD")
            if current == old_sha:
                return True
            return (
                current == target and _git(path, "reset", "--hard", old_sha) is not None
                and _git(path, "rev-parse", "HEAD") == old_sha
            )

    elif strategy == "pip_venv":
        python = str(path)
        old = install.health.versions
        if not _pip_ready(path) or _package_versions(path, install.dependencies) != old:
            raise UpgradeError("Configured Python environment changed since probing.")
        prefix = ["install", "--python", python, "--no-deps"]
        if engine == "h3metal":
            prefix.extend(("--default-index", "https://pypi.org/simple"))
        targets = install.health.remote_versions

        def update() -> str:
            nonlocal mutation_attempted
            specs = [f"{pkg}=={targets[pkg].removeprefix('v')}" if pkg in targets else pkg for pkg in old]
            mutation_attempted = True
            if _uv([*prefix, "--upgrade", *specs], env) is None:
                raise UpgradeError("Package installation failed.")
            versions = _pip_verify(install, env)
            if any(versions[pkg] != value.removeprefix("v") for pkg, value in targets.items()):
                raise UpgradeError("Installed package did not match the requested version.")
            return ", ".join(f"{pkg} {version}" for pkg, version in versions.items())

        def rollback() -> bool:
            changed = _package_versions(path, install.dependencies)
            pins = [f"{pkg}=={version}" for pkg, version in old.items() if changed.get(pkg) != version]
            if pins and _uv([*prefix, *pins], env) is None:
                return False
            return _package_versions(path, install.dependencies) == old

    else:
        raise UpgradeError(plan.backup_note)

    started = datetime.now(UTC)

    def record(
        outcome: Outcome, version: str | None,
    ) -> UpgradeRecord:
        return UpgradeRecord(
            engine=engine, strategy=strategy, started_at=started, finished_at=datetime.now(UTC),
            previous_version=previous, installed_version=version, outcome=outcome,
            rollback_commands=plan.rollback_commands,
        )

    try:
        installed = update()
        result = record("applied", installed)
        _save_history(history_path, [*records, result])
    except (OSError, UpgradeError) as exc:
        restored = False
        if mutation_attempted:
            try:
                restored = rollback()
            except (OSError, UpgradeError):
                restored = False
            failed = record("rolled_back" if restored else "rollback_failed", previous if restored else None)
        else:
            failed = record("failed", None)
        try:
            _save_history(history_path, [*records, failed])
        except OSError:
            history_note = " Upgrade history could not be written."
        else:
            history_note = ""
        message = str(exc) if isinstance(exc, UpgradeError) else "Upgrade mutation or history write failed."
        outcome = " Previous installation restored." if restored else " Rollback could not be verified."
        raise UpgradeError(
            f"{engine}: {message}{outcome if mutation_attempted else ''}{history_note}", outcome=failed.outcome,
        ) from None
    return result


async def apply_upgrade(
    engine_name: str, config: TarmacConfig, catalog: ModelCatalog, *, dry_run: bool = True,
    scheduler: MemoryLeaseScheduler | None = None, history_path: Path | None = None,
    check_remote: bool = False, home: Path | None = None,
) -> UpgradePlan | UpgradeRecord:
    engine, = _select(engine_name)
    home = home if home is not None else Path.home()
    if dry_run:
        return await plan_upgrade(engine, config, catalog, check_remote=check_remote, home=home)
    history_path = history_path if history_path is not None else config.database.path.parent / DEFAULT_HISTORY.name
    protected = _protected_roots(config, catalog, home)
    if not _trusted_path(history_path, protected):
        raise UpgradeError("Upgrade history must be outside protected model and application directories.")

    async def apply() -> UpgradeRecord:
        volume = await asyncio.to_thread(_volume, config)
        install = await asyncio.to_thread(_inventory, engine, config, catalog, home, volume.mounted)
        if check_remote:
            await _remote([install])
        plan = await asyncio.to_thread(_plan, install, home, protected)
        if not plan.safe_auto_apply:
            reason = {
                "check_remote": "Check remote releases to find a verified upgrade.",
                "current": "The installed version is already up to date.",
                "unavailable": "The release directory is not eligible for automatic upgrades.",
            }.get(plan.availability, plan.backup_note)
            raise UpgradeError(f"{engine}: {reason}")
        build_subprocess_env(config.storage)
        affected = {engine}
        if plan.strategy == "pip_venv" and install.path is not None:
            owning_root = _venv_root(install.path)
            for other in (*PACKAGES, "comfyui"):
                if other == engine:
                    continue
                other_install = await asyncio.to_thread(_inventory, other, config, catalog, home, volume.mounted)
                if any(_venv_root(python) == owning_root for python in other_install.running_from):
                    affected.add(other)

        @asynccontextmanager
        async def drained():
            if scheduler is None:
                yield
            else:
                async with scheduler.engine_maintenance(affected):
                    yield

        try:
            with _history(history_path) as records:
                async with drained():
                    env = build_subprocess_env(config.storage)
                    if plan.strategy in {"pip_venv", "github_release", "script_updater"}:
                        Path(env["TMPDIR"]).mkdir(parents=True, exist_ok=True)
                    return await asyncio.to_thread(_mutate, plan, install, env, history_path, records)
        except OSError:
            raise UpgradeError("Could not prepare upgrade history or SSD temporary storage.") from None

    task = asyncio.create_task(apply())
    try:
        return await asyncio.shield(task)
    except asyncio.CancelledError:
        # Keep the scheduler fence and history lock until the upgrade or rollback finishes.
        while not task.done():
            try:
                await asyncio.shield(task)
            except asyncio.CancelledError:
                continue
            except Exception:  # noqa: BLE001 - propagate cancellation once the upgrade has finished.
                break
        if not task.cancelled():
            task.exception()
        raise
