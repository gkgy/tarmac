from asyncio import Event
from dataclasses import dataclass, field
from datetime import datetime
from enum import StrEnum
from pathlib import Path
from typing import Any, Literal
from uuid import UUID

from pydantic import BaseModel, ConfigDict, Field, model_validator


class Modality(StrEnum):
    LLM = "llm"
    VLM = "vlm"
    IMAGE = "image"
    VIDEO = "video"
    ASR = "asr"
    TTS = "tts"
    OCR = "ocr"
    EMBEDDING = "embedding"
    DECISION = "decision"


class ResidencyTier(StrEnum):
    MICRO = "micro"
    WARM = "warm"
    EXCLUSIVE = "exclusive"


class ModelSpec(BaseModel):
    model_config = ConfigDict(frozen=True)

    id: str = Field(min_length=1)
    name: str
    modality: Modality
    engine: str
    path: Path
    est_ram_gb: float = Field(gt=0, allow_inf_nan=False)
    tier: ResidencyTier
    idle_ttl_sec: float = Field(default=0, ge=0, allow_inf_nan=False)
    policy: Literal["pinned_coop", "interactive", "background"] = "interactive"
    allocation: Literal["on_demand", "coop_active", "pinned_coop"] = "on_demand"
    quantization: str | None = None
    source: str | None = None
    requires_external_ssd: bool = True
    tags: list[str] = Field(default_factory=list)
    engine_config: dict[str, Any] = Field(default_factory=dict)

    @model_validator(mode="before")
    @classmethod
    def _lift_server_bin(cls, data: Any) -> Any:
        if isinstance(data, dict) and "server_bin" in data and data["server_bin"] is not None:
            cfg = dict(data.get("engine_config") or {})
            cfg.setdefault("server_bin", data["server_bin"])
            data = {**data, "engine_config": cfg}
        return data

    @property
    def server_bin(self) -> str | None:
        raw = self.engine_config.get("server_bin")
        return raw if isinstance(raw, str) else None


class MemorySnapshot(BaseModel):
    total_gb: float
    used_gb: float
    available_gb: float
    wired_gb: float
    swap_used_gb: float
    swap_total_gb: float
    pressure_level: str
    kernel_pressure_level: int | None = None


class VolumeStatus(BaseModel):
    mounted: bool
    total_gb: float = 0
    used_gb: float = 0
    free_gb: float = 0
    healthy: bool
    message: str


class SlotState(StrEnum):
    LOADING = "loading"
    READY = "ready"
    DRAINING = "draining"
    UNLOADING = "unloading"


class LoadedSlot(BaseModel):
    model_config = ConfigDict(arbitrary_types_allowed=True)

    model: ModelSpec
    state: SlotState = SlotState.LOADING
    allocated_gb: float
    active_requests: int = 0
    background_owned: bool = False
    loaded_at: float | None = None
    last_used_at: float
    drain_event: Event = Field(default_factory=Event, exclude=True)


class LeaseHandle(BaseModel):
    model_config = ConfigDict(frozen=True)

    id: UUID
    model_id: str
    source: str = "unknown"


class JobStatus(StrEnum):
    QUEUED = "queued"
    RUNNING = "running"
    COMPLETED = "completed"
    FAILED = "failed"
    CANCELLED = "cancelled"


class JobRecord(BaseModel):
    activity: dict = Field(default_factory=dict)
    id: str
    model_id: str
    modality: Modality
    payload: dict[str, Any]
    priority: int
    status: JobStatus
    created_at: datetime
    updated_at: datetime
    result: dict[str, Any] | None = None
    error: str | None = None
    progress: float | None = None
    phase: str | None = None


class InvokeRequest(BaseModel):
    chat_alias: str | None = None
    model_id: str
    payload: dict[str, Any]


class InvokeResult(BaseModel):
    data: dict[str, Any]


class ModelCatalog(BaseModel):
    models: list[ModelSpec]

    @model_validator(mode="after")
    def check_unique_ids(self):
        if len({model.id for model in self.models}) != len(self.models):
            raise ValueError("Model IDs must be unique")
        names = {model.id for model in self.models}
        for model in self.models:
            for alias in model.engine_config.get("client_aliases", []):
                if alias in names:
                    raise ValueError(f"Duplicate client alias: {alias}")
                names.add(alias)
        return self


@dataclass
class ProcessStatus:
    name: str
    pid: int
    process_name: str
    cmdline_summary: str
    footprint_gb: float | None = None


Residency = Literal["loaded", "idle", "auth_required", "unknown", "port_conflict"]


@dataclass
class ExternalServiceStatus:
    name: str
    port: int
    listening: bool = False
    residency: Residency = "unknown"
    models: list[str] = field(default_factory=list)
    auth_required: bool = False
    pid: int | None = None
    process_name: str | None = None
    cmdline_summary: str | None = None
    footprint_gb: float | None = None
    uncompressed_gb: float | None = None
    loaded_models: list[str] = field(default_factory=list)
    category: Literal["cooperative", "unmanaged", "conflict"] = "unmanaged"
