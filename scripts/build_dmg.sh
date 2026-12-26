#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
: "${UV_CACHE_DIR:?Set UV_CACHE_DIR to the cache on the verified build volume}"
# Resolve and guard the release destination before creating any build directories.
guard_python="${TARMAC_BUILD_PYTHON:-python3}"
out=$(PYTHONPATH=src "$guard_python" -c 'import os, sys; from pathlib import Path; from tarmac.config import StorageConfig, load_tarmac_config; from tarmac.core.volume import VolumeGuard
arg = sys.argv[1]
override = os.environ.get("TARMAC_BUILD_VOLUME")
if override:
    root = Path(override).expanduser().resolve()
    p = Path(arg).resolve() if arg else (root / "Outputs/tarmac/v0.7.7-dist")
    s = StorageConfig(external_root=root, models_root=root/"Models", caches_root=root/"Caches", outputs_root=p, min_free_gb=5.0)
else:
    s = load_tarmac_config().storage
    p = Path(arg).resolve() if arg else (s.outputs_root / "v0.7.7-dist")
    if not (VolumeGuard(s).status().healthy and p.is_relative_to(s.external_root.resolve())) and len(p.parts) >= 3 and p.parts[1] == "Volumes":
        root = Path("/", p.parts[1], p.parts[2])
        s = StorageConfig(external_root=root, models_root=root/"Models", caches_root=root/"Caches", outputs_root=p, min_free_gb=5.0)
assert VolumeGuard(s).status().healthy and p.is_relative_to(s.external_root.resolve()), "healthy external build volume required"
print(p)' "${1:-}")
mkdir -p "$out"
work=$(mktemp -d "$out/build.noindex.XXXXXX")
# swift-driver uses a short ASCII temporary path for its Unix-domain socket.
aliasdir=$(mktemp -d /tmp/tarmac-build.XXXXXX)
ln -s "$work" "$aliasdir/work"
trap 'rm -rf "$work" "$aliasdir"' EXIT
export UV_PROJECT_ENVIRONMENT="$work/venv" TMPDIR="$aliasdir/work/"
uv sync --locked --python 3.12 --no-dev --no-install-project
PYTHONPATH=src "$UV_PROJECT_ENVIRONMENT/bin/python" scripts/build_dmg.py "$out"

