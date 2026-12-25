import os
import subprocess
from pathlib import Path

import yaml
from pydantic import BaseModel, Field, model_validator

from tarmac.models import ModelCatalog
from tarmac.registry.branding import Badge, BrandStyle, Verbosity


class ServerConfig(BaseModel):
    host: str
    port: int = Field(ge=1, le=65535)


class MemoryConfig(BaseModel):
    total_system_gb: float = Field(gt=0, allow_inf_nan=False)
    soft_budget_gb: float = Field(gt=0, allow_inf_nan=False)
    hard_budget_gb: float = Field(gt=0, allow_inf_nan=False)
    micro_budget_gb: float = Field(ge=0, allow_inf_nan=False)
    system_reserve_gb: float = Field(ge=0, allow_inf_nan=False)
    reaper_interval_sec: float = Field(gt=0, allow_inf_nan=False)
    drain_timeout_sec: float = Field(gt=0, allow_inf_nan=False)
    foreground_grace_sec: float = Field(default=15, ge=0, allow_inf_nan=False)
    enforce_live_pressure: bool
    swap_hard_limit_gb: float = Field(default=32.0, gt=0, allow_inf_nan=False)

    @model_validator(mode="after")
    def check_budgets(self):
        if not self.micro_budget_gb <= self.soft_budget_gb <= self.hard_budget_gb:
            raise ValueError("Memory budgets must be ordered micro <= soft <= hard")
        if self.hard_budget_gb + self.system_reserve_gb > self.total_system_gb:
            raise ValueError("Hard budget and system reserve exceed total system memory")
        return self


class StorageConfig(BaseModel):
    user_storage: bool = False
    external_root: Path
    models_root: Path
    caches_root: Path
    outputs_root: Path
    min_free_gb: float = Field(ge=0, allow_inf_nan=False)


class DatabaseConfig(BaseModel):
    path: Path


class NightRestConfig(BaseModel):
    enabled: bool
    start_hour: int = Field(ge=0, le=23)
    end_hour: int = Field(ge=0, le=23)


class TarmacConfig(BaseModel):
    branding_style: BrandStyle = "classic"
    badge_style: Badge | None = None
    verbosity: Verbosity = "full"
    custom_aliases: dict[str, str] = Field(default_factory=dict)
    naming_history: dict[str, str] = Field(default_factory=dict)
    sync_orca_models: bool = False
    shared_gateway: bool = False
    external_coordination: bool = False
    external_launchctl_stop: bool = False
    tool_loop_guard: bool = True
    server: ServerConfig
    memory: MemoryConfig
    storage: StorageConfig
    database: DatabaseConfig
    night_rest: NightRestConfig


_DEFAULT_CONFIG = Path("config/tarmac.yaml")
_LEGACY_CONFIG = Path("config/legion.yaml")


def resolve_tarmac_home() -> Path:
    configured_home = os.environ.get("TARMAC_HOME")
    if configured_home:
        return Path(configured_home).expanduser().resolve()
    cwd = Path.cwd()
    if (cwd / _DEFAULT_CONFIG).is_file() or (cwd / _LEGACY_CONFIG).is_file():
        return cwd
    project_root = Path(__file__).resolve().parents[2]
    return project_root if (project_root / _DEFAULT_CONFIG).is_file() else cwd


def config_directory() -> Path:
    if directory := os.environ.get("TARMAC_CONFIG_DIR"):
        return Path(directory).expanduser().resolve()
    legacy = resolve_tarmac_home() / "config"
    personal = Path.home() / ".tarmac"
    if ((os.environ.get("TARMAC_HOME") or not (personal / "tarmac.yaml").exists())
            and any((legacy / n).is_file() for n in ("tarmac.yaml", "legion.yaml"))):
        return legacy
    return personal


def recommended_memory(total: float | None = None) -> MemoryConfig:
    if total is None:
        total = int(subprocess.check_output(["/usr/sbin/sysctl", "-n", "hw.memsize"], text=True)) / 1024**3
    hard = round(total * .77, 2)
    return MemoryConfig(total_system_gb=total, soft_budget_gb=round(total * .62, 2),
                        hard_budget_gb=hard, micro_budget_gb=min(6, max(3, total / 16)),
                        system_reserve_gb=round(total - hard, 2), reaper_interval_sec=15,
                        drain_timeout_sec=60, enforce_live_pressure=True)


def fresh_config(directory: Path) -> TarmacConfig:
    volumes = mounted_volumes()
    root = next((p for p in volumes if (p / "Models").is_dir()), directory / "storage")
    return TarmacConfig(branding_style="prefix", server=ServerConfig(host="127.0.0.1", port=int(os.environ.get("TARMAC_PORT", "19000"))), memory=recommended_memory(),
        storage=StorageConfig(external_root=root, models_root=root / "Models", caches_root=root / "Caches",
                              outputs_root=root / "outputs", min_free_gb=5, user_storage=root == directory / "storage"),
        database=DatabaseConfig(path=directory / "tarmac.sqlite3"),
        night_rest=NightRestConfig(enabled=False, start_hour=1, end_hour=7))


def mounted_volumes() -> list[Path]:
    volumes = Path("/Volumes")
    return sorted(p for p in volumes.glob("*") if not p.is_symlink() and os.path.ismount(p))


def load_tarmac_config(path: str | Path | None = None) -> TarmacConfig:
    if path is not None:
        return TarmacConfig.model_validate(yaml.safe_load(Path(path).read_text(encoding="utf-8")))
    directory = config_directory()
    source = directory / "tarmac.yaml"
    if not source.is_file():
        source = directory / "legion.yaml"
    if not source.is_file():
        return fresh_config(directory)
    config = load_tarmac_config(source)
    if not config.database.path.is_absolute():
        base = directory.parent if directory == resolve_tarmac_home() / "config" else directory
        config.database.path = base / config.database.path
    return config


def load_model_catalog(path: str | Path | None = None) -> ModelCatalog:
    catalog_path = Path(path) if path is not None else config_directory() / "models.yaml"
    if path is None and not catalog_path.exists():
        return ModelCatalog(models=[])
    with catalog_path.open(encoding="utf-8") as stream:
        return ModelCatalog.model_validate(yaml.safe_load(stream))
