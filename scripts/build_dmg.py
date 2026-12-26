"""Build and verify the offline Apple Silicon drag-install image."""
import argparse
import hashlib
import os
import plistlib
import re
import shutil
import subprocess
import sys
import sysconfig
import tempfile
from pathlib import Path

from tarmac.config import StorageConfig, load_tarmac_config
from tarmac.core.launcher import _write_bundle
from tarmac.core.volume import VolumeGuard

REPO = Path(__file__).resolve().parents[1]
IMAGE = "Tarmac-v0.7.7-Installer.dmg"


def _resolve_build_storage(output: Path) -> StorageConfig:
    override = os.environ.get("TARMAC_BUILD_VOLUME")
    if override:
        root = Path(override).expanduser().resolve()
        return StorageConfig(
            external_root=root,
            models_root=root / "Models",
            caches_root=root / "Caches",
            outputs_root=output.resolve(),
            min_free_gb=5.0,
        )
    storage = load_tarmac_config(REPO / "config/tarmac.yaml").storage
    if VolumeGuard(storage).status().healthy and output.resolve().is_relative_to(storage.external_root.resolve()):
        return storage
    resolved = output.resolve()
    parts = resolved.parts
    if len(parts) >= 3 and parts[0] == "/" and parts[1] == "Volumes":
        root = Path("/", parts[1], parts[2])
        return StorageConfig(
            external_root=root,
            models_root=root / "Models",
            caches_root=root / "Caches",
            outputs_root=resolved,
            min_free_gb=5.0,
        )
    return storage


def assert_clean(root, forbidden):
    count = 0
    patterns = [term.encode(enc) for term in forbidden if term for enc in ("utf-8", "utf-16-le", "utf-16-be")]
    credentials = re.compile(rb"-----BEGIN (?:RSA |EC |OPENSSH )?PRIVATE KEY-----\r?\n[A-Za-z0-9+/]{32}|(?:sk-proj-|ghp_|hf_)[A-Za-z0-9_-]{30,}")
    files = list(root.rglob("*"))
    for path in files:
        if path.is_symlink():
            if path == root / "Applications" and os.readlink(path) == "/Applications":
                continue
            raise ValueError(f"Unexpected symlink: {path.relative_to(root)}")
        if not path.is_file():
            continue
        relative = path.relative_to(root)
        if path.suffix.lower() in {".db", ".sqlite", ".sqlite3", ".log", ".pyc", ".grist", ".env", ".key"} or path.name in {".env", "models.yaml", "daemon.json", ".DS_Store"}:
            raise ValueError(f"Private state file: {relative}")
        data = path.read_bytes()
        if any(token in data or token in os.fsencode(relative) for token in patterns) or credentials.search(data):
            raise ValueError(f"Private data in {relative}")
        count += 1
    return count


def runtime(resources):
    root = resources / "runtime"
    binary = root / "bin"
    binary.mkdir(parents=True)
    shutil.copy2(Path(sys._base_executable).resolve(), binary / "python3.12")
    std = root / "lib/python3.12"
    ignore = shutil.ignore_patterns("__pycache__", "*.pyc", ".DS_Store", "test", "tests", "site-packages",
                                     "idlelib", "ensurepip", "tkinter", "*.a", "config-3.12-*", "turtledemo")
    shutil.copytree(sysconfig.get_path("stdlib"), std, ignore=ignore)
    # uv relocates these compiler paths to the build interpreter on installation.
    # Bind them to the installed bundle at import time instead.
    for config in std.glob("_sysconfigdata*.py"):
        data = config.read_text().replace(str(Path(sys.base_prefix).resolve()), "@TARMAC_RUNTIME@")
        config.write_text(data + "\nimport sys\nbuild_time_vars = {k: v.replace('@TARMAC_RUNTIME@', sys.base_prefix) "
                          "if isinstance(v, str) else v for k, v in build_time_vars.items()}\n")
    package_dir = std / "site-packages"
    # The build environment is synced strictly from uv.lock with runtime dependencies only.
    shutil.copytree(sysconfig.get_path("purelib"), package_dir,
                    ignore=shutil.ignore_patterns("__pycache__", "*.pyc", "tests", ".DS_Store", "direct_url.json",
                                                  "*.pth", "RECORD", "INSTALLER", "REQUESTED", "uv_cache.json",
                                                  "tarmac", "tarmac-*.dist-info", "_editable*"))
    shutil.copytree(REPO / "src/tarmac", package_dir / "tarmac", ignore=ignore)
    for name, entry in {"tarmac": ("tarmac.cli", "app"), "tarmacd": ("tarmac.gateway.app", "main"),
                        "tarmac-mcp": ("tarmac.mcp.server", "main")}.items():
        module, func = entry
        path = binary / name
        path.write_text(f"from {module} import {func}\n{func}()\n")
        path.chmod(0o755)
    for path in Path(sys.base_prefix).glob("LICENSE*"):
        if path.is_file():
            shutil.copyfile(path, root / path.name)


def run(*args):
    subprocess.run(list(map(str, args)), check=True)


def build(output):
    storage = _resolve_build_storage(output)
    if not VolumeGuard(storage).status().healthy or not output.resolve().is_relative_to(storage.external_root.resolve()):
        raise SystemExit("Choose an output directory on a mounted healthy external build volume (or set TARMAC_BUILD_VOLUME)")
    output.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(suffix=".noindex", dir=output) as temp:
        stage = Path(temp) / "image"
        app = stage / "Tarmac.app"
        resources = app / "Contents/Resources"
        _write_bundle(app, Path(temp))
        runtime(resources)
        shutil.copy2(REPO / "scripts/bootstrap.sh", resources / "bootstrap.sh")
        (resources / "bootstrap.sh").chmod(0o755)
        if (REPO / "LICENSE").is_file():
            shutil.copy2(REPO / "LICENSE", resources / "LICENSE")
        run("codesign", "--force", "--deep", "--sign", "-", app)
        (stage / "Applications").symlink_to("/Applications")
        forbidden = [str(Path.home()), storage.external_root.name]
        print("Stage scan:", assert_clean(stage, forbidden), "files", flush=True)
        image = Path(temp) / IMAGE
        run("hdiutil", "create", "-quiet", "-fs", "HFS+", "-format", "UDZO", "-volname", "Tarmac 0.7.7",
            "-srcfolder", stage, image)
        result = plistlib.loads(subprocess.check_output(["hdiutil", "attach", "-plist", "-readonly", "-nobrowse",
                                                       "-noautoopen", str(image)]))
        device = result["system-entities"][0]["dev-entry"]
        try:
            mount = Path(next(x["mount-point"] for x in result["system-entities"] if "mount-point" in x))
            run("codesign", "--verify", "--deep", "--strict", mount / "Tarmac.app")
            count = assert_clean(mount, forbidden)
            run(mount / "Tarmac.app/Contents/Resources/bootstrap.sh", "tarmac", "--version")
        finally:
            run("hdiutil", "detach", device)
        image.replace(output / IMAGE)
        print(f"Verified {count} mounted files. SHA-256 {hashlib.sha256((output / IMAGE).read_bytes()).hexdigest()}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("output", type=Path)
    build(parser.parse_args().output)

