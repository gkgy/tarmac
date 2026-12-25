import os
import shutil
from pathlib import Path

from tarmac.config import StorageConfig
from tarmac.core.memory import GIB
from tarmac.models import VolumeStatus


class VolumeUnavailableError(RuntimeError):
    pass


class VolumeGuard:
    def __init__(self, storage_cfg: StorageConfig):
        self.config = storage_cfg

    def status(self) -> VolumeStatus:
        root = self.config.external_root
        try:
            local = self.config.user_storage and not root.is_relative_to("/Volumes")
            if local:
                root.mkdir(exist_ok=True, parents=True)
            if (
                root == root.parent or root.is_symlink() or not root.is_dir()
                or not (local or os.path.ismount(root) or root.stat().st_dev != root.parent.stat().st_dev)
            ):
                return VolumeStatus(mounted=False, healthy=False, message=f"Volume not mounted: {root}")
            usage = shutil.disk_usage(root)
        except OSError as exc:
            return VolumeStatus(mounted=False, healthy=False, message=f"Volume unavailable: {exc}")
        free = usage.free / GIB
        healthy = free >= self.config.min_free_gb
        return VolumeStatus(
            mounted=True, total_gb=usage.total / GIB, used_gb=usage.used / GIB,
            free_gb=free, healthy=healthy,
            message="Volume ready" if healthy else f"Low free space: {free:.1f} GiB",
        )


def build_subprocess_env(storage_cfg: StorageConfig) -> dict[str, str]:
    status = VolumeGuard(storage_cfg).status()
    if not status.healthy:
        raise VolumeUnavailableError(status.message)
    root = storage_cfg.external_root.resolve()
    cache = storage_cfg.caches_root / "huggingface"
    overrides: dict[str, Path] = {
        "HF_HOME": cache,
        "HUGGINGFACE_HUB_CACHE": cache / "hub",
        "HF_HUB_CACHE": cache / "hub",
        "UV_CACHE_DIR": storage_cfg.caches_root / "uv",
        "TORCH_HOME": storage_cfg.caches_root / "torch",
        "XDG_CACHE_HOME": storage_cfg.caches_root,
        "TMPDIR": storage_cfg.outputs_root / "tmp",
        "TARMAC_MODELS_ROOT": storage_cfg.models_root,
        "TARMAC_OUTPUTS_ROOT": storage_cfg.outputs_root,
        "LEGION_MODELS_ROOT": storage_cfg.models_root,
        "LEGION_OUTPUTS_ROOT": storage_cfg.outputs_root,
    }
    resolved = {key: path.resolve() for key, path in overrides.items()}
    if any(not path.is_relative_to(root) for path in resolved.values()):
        raise VolumeUnavailableError("Configured engine paths must stay on the external volume")
    return os.environ | {key: str(path) for key, path in resolved.items()} | {
        "HF_HUB_OFFLINE": "1",
        "HF_HUB_DISABLE_TELEMETRY": "1",
    }
