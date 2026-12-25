"""Client sync drift verification and pre/post-update release snapshot gating."""

from __future__ import annotations

import hashlib
import json
import subprocess
from datetime import UTC, datetime
from pathlib import Path
from typing import Any, Literal

from pydantic import BaseModel, Field

from tarmac.config import config_directory, load_model_catalog
from tarmac.core.parameters import (
    OPENAI_BASE_URL,
    chat_models,
    client_model_capabilities,
    context_window,
)
from tarmac.models import Modality, ModelCatalog, ModelSpec

DEFAULT_APP_PATH = Path("/Applications/Tarmac.app")


class ConfigDrift(BaseModel):
    client: str
    field: str
    model_id: str | None = None
    expected: Any = None
    actual: Any = None
    severity: Literal["error", "warning"] = "error"
    message: str


class ClientSyncReport(BaseModel):
    client: str
    path: str
    registered: bool
    consistent: bool
    checked_models: int = 0
    drifts: list[ConfigDrift] = Field(default_factory=list)


class AppSignatureInfo(BaseModel):
    path: str
    exists: bool
    signed: bool = False
    adhoc: bool = False
    signature: str | None = None
    cdhash: str | None = None
    team_identifier: str | None = None
    identifier: str | None = None


class SnapshotFinding(BaseModel):
    area: Literal["catalog", "pi_models", "app_signature"]
    code: str
    severity: Literal["error", "warning"]
    message: str
    model_id: str | None = None
    provider: str | None = None
    before: Any = None
    after: Any = None


class ReleaseSnapshot(BaseModel):
    captured_at: str
    catalog: dict[str, Any]
    pi_models: dict[str, Any]
    app_signature: AppSignatureInfo


class SnapshotComparison(BaseModel):
    passed: bool
    errors: list[SnapshotFinding] = Field(default_factory=list)
    warnings: list[SnapshotFinding] = Field(default_factory=list)


def _provider_digest(provider: object) -> str:
    canonical = json.dumps(provider, sort_keys=True, ensure_ascii=False, separators=(",", ":"))
    return hashlib.sha256(canonical.encode("utf-8")).hexdigest()


def strata_configured_context(model: ModelSpec) -> int | None:
    """Read --max-context from a Strata model's config_file if present on disk."""
    if model.engine != "strata":
        return None
    raw_path = model.engine_config.get("config_file")
    if not isinstance(raw_path, str) or not raw_path:
        return None
    path = Path(raw_path).expanduser()
    try:
        data = json.loads(path.read_text(encoding="utf-8-sig"))
    except (OSError, ValueError):
        return None
    args = data.get("args") if isinstance(data, dict) else None
    if not isinstance(args, list):
        return None
    for index, token in enumerate(args[:-1]):
        if token == "--max-context":
            try:
                value = int(args[index + 1])
            except (TypeError, ValueError):
                return None
            return value if value > 0 else None
    return None


def check_pi_models_consistency(
    home: Path,
    catalog: ModelCatalog,
    *,
    expected_base_url: str = OPENAI_BASE_URL,
    require_registered: bool = False,
    include_discovered: bool = False,
    check_engine_configs: bool = False,
    pi_models_path: Path | None = None,
) -> ClientSyncReport:
    """Compare Pi's ~/.pi/agent/models.json against Tarmac's model capability truth."""
    path = pi_models_path or (home / ".pi" / "agent" / "models.json")
    drifts: list[ConfigDrift] = []

    if not path.is_file():
        if require_registered:
            drifts.append(ConfigDrift(
                client="pi", field="provider", expected="present", actual="missing_file",
                message=f"Pi models config not found at {path}.",
            ))
        return ClientSyncReport(
            client="pi", path=str(path), registered=False, consistent=not drifts, drifts=drifts,
        )

    try:
        doc = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        drifts.append(ConfigDrift(
            client="pi", field="provider", expected="valid_json", actual="invalid_json",
            message=f"Pi models config at {path} is unreadable or invalid JSON.",
        ))
        return ClientSyncReport(
            client="pi", path=str(path), registered=False, consistent=False, drifts=drifts,
        )

    providers = doc.get("providers") if isinstance(doc, dict) else None
    tarmac_provider = providers.get("tarmac") if isinstance(providers, dict) else None
    if not isinstance(tarmac_provider, dict):
        if require_registered:
            drifts.append(ConfigDrift(
                client="pi", field="provider", expected="present", actual="absent",
                message=f"providers.tarmac is absent in {path}.",
            ))
        return ClientSyncReport(
            client="pi", path=str(path), registered=False, consistent=not drifts, drifts=drifts,
        )

    actual_base_url = tarmac_provider.get("baseUrl")
    if actual_base_url != expected_base_url:
        drifts.append(ConfigDrift(
            client="pi", field="baseUrl", expected=expected_base_url, actual=actual_base_url,
            message=f"Pi providers.tarmac.baseUrl drift: expected {expected_base_url!r}, got {actual_base_url!r}.",
        ))

    raw_models = tarmac_provider.get("models")
    if not isinstance(raw_models, list):
        drifts.append(ConfigDrift(
            client="pi", field="models", expected="list", actual=type(raw_models).__name__,
            message="Pi providers.tarmac.models is not a list.",
        ))
        return ClientSyncReport(
            client="pi", path=str(path), registered=True, consistent=False, drifts=drifts,
        )

    actual_by_id = {
        row["id"]: row for row in raw_models if isinstance(row, dict) and isinstance(row.get("id"), str)
    }

    checked = 0
    for model in chat_models(catalog):
        if model.source and not include_discovered and model.id not in actual_by_id:
            continue
        checked += 1
        expected = client_model_capabilities(model)
        actual = actual_by_id.get(model.id)
        if actual is None:
            drifts.append(ConfigDrift(
                client="pi", model_id=model.id, field="model", expected="present", actual="missing",
                message=f"{model.id}: missing from Pi providers.tarmac.models.",
            ))
            continue

        actual_ctx = actual.get("contextWindow")
        if type(actual_ctx) is not int or actual_ctx != expected["contextWindow"]:
            kind = "shrunk" if type(actual_ctx) is int and actual_ctx < expected["contextWindow"] else "mismatch"
            drifts.append(ConfigDrift(
                client="pi", model_id=model.id, field="contextWindow",
                expected=expected["contextWindow"], actual=actual_ctx,
                message=(
                    f"{model.id}: contextWindow {kind} "
                    f"(expected {expected['contextWindow']}, actual {actual_ctx})."
                ),
            ))

        actual_max = actual.get("maxTokens")
        if type(actual_max) is not int or actual_max != expected["maxTokens"]:
            drifts.append(ConfigDrift(
                client="pi", model_id=model.id, field="maxTokens",
                expected=expected["maxTokens"], actual=actual_max,
                message=(
                    f"{model.id}: maxTokens drift "
                    f"(expected {expected['maxTokens']}, actual {actual_max})."
                ),
            ))

        actual_reasoning = actual.get("reasoning") if "reasoning" in actual else None
        if actual_reasoning is not expected["reasoning"]:
            status = "missing" if "reasoning" not in actual else f"actual {actual_reasoning!r}"
            drifts.append(ConfigDrift(
                client="pi", model_id=model.id, field="reasoning",
                expected=expected["reasoning"], actual=actual_reasoning,
                message=f"{model.id}: reasoning drift (expected {expected['reasoning']!r}, {status}).",
            ))

        actual_input = actual.get("input")
        if actual_input != expected["input"]:
            drifts.append(ConfigDrift(
                client="pi", model_id=model.id, field="input",
                expected=expected["input"], actual=actual_input,
                message=f"{model.id}: input modalities drift (expected {expected['input']}, actual {actual_input}).",
            ))

        if check_engine_configs:
            engine_ctx = strata_configured_context(model)
            catalog_ctx = context_window(model)
            if engine_ctx is not None and engine_ctx != catalog_ctx:
                drifts.append(ConfigDrift(
                    client="pi", model_id=model.id, field="engine_context",
                    expected=engine_ctx, actual=catalog_ctx, severity="warning",
                    message=(
                        f"{model.id}: catalog context_size ({catalog_ctx}) differs from "
                        f"Strata config_file --max-context ({engine_ctx})."
                    ),
                ))

    consistent = not any(drift.severity == "error" for drift in drifts)
    return ClientSyncReport(
        client="pi", path=str(path), registered=True, consistent=consistent,
        checked_models=checked, drifts=drifts,
    )


def verify_client_sync_consistency(
    home: Path,
    catalog: ModelCatalog,
    *,
    clients: tuple[str, ...] = ("pi",),
    expected_base_url: str = OPENAI_BASE_URL,
    require_registered: bool = False,
    include_discovered: bool = False,
    check_engine_configs: bool = False,
) -> list[ClientSyncReport]:
    """Run client sync consistency checks across all requested clients."""
    reports: list[ClientSyncReport] = []
    for client in clients:
        if client == "pi":
            reports.append(check_pi_models_consistency(
                home, catalog,
                expected_base_url=expected_base_url,
                require_registered=require_registered,
                include_discovered=include_discovered,
                check_engine_configs=check_engine_configs,
            ))
        else:
            raise ValueError(f"Unsupported consistency check client: {client}")
    return reports


def parse_codesign_output(output: str, path: Path) -> AppSignatureInfo:
    """Parse `codesign -dvvv` output into structured signature metadata."""
    info = AppSignatureInfo(path=str(path), exists=True)
    for raw_line in output.splitlines():
        line = raw_line.strip()
        if line.startswith("Identifier="):
            info.identifier = line.split("=", 1)[1].strip() or None
        elif line.startswith("CDHash="):
            info.cdhash = line.split("=", 1)[1].strip() or None
        elif line.startswith("Signature="):
            info.signature = line.split("=", 1)[1].strip() or None
            if info.signature:
                info.signed = True
                if info.signature == "adhoc":
                    info.adhoc = True
        elif line.startswith("TeamIdentifier="):
            value = line.split("=", 1)[1].strip()
            info.team_identifier = None if value in {"", "not set"} else value
        elif line.startswith("CodeDirectory ") and "(adhoc)" in line:
            info.signed = True
            info.adhoc = True
    if info.cdhash and not info.signed:
        info.signed = True
    return info


def inspect_app_signature(app_path: Path = DEFAULT_APP_PATH) -> AppSignatureInfo:
    """Read-only inspection of a macOS .app bundle's code signature."""
    path = Path(app_path).expanduser()
    if not path.exists():
        return AppSignatureInfo(path=str(path), exists=False)
    try:
        result = subprocess.run(
            ["codesign", "-dvvv", str(path)],
            capture_output=True, text=True, timeout=5, check=False,
        )
    except (OSError, subprocess.TimeoutExpired):
        return AppSignatureInfo(path=str(path), exists=True, signed=False)
    combined = f"{result.stdout}\n{result.stderr}"
    if result.returncode != 0 and "CDHash=" not in combined and "Signature=" not in combined:
        return AppSignatureInfo(path=str(path), exists=True, signed=False)
    return parse_codesign_output(combined, path)


def capture_release_snapshot(
    *,
    catalog_path: Path | None = None,
    pi_models_path: Path | None = None,
    app_path: Path = DEFAULT_APP_PATH,
    home: Path | None = None,
) -> ReleaseSnapshot:
    """Capture a credential-free pre/post update snapshot of catalog, Pi config, and app signature."""
    user_home = home or Path.home()
    resolved_catalog = Path(catalog_path).expanduser() if catalog_path else (config_directory() / "models.yaml")
    resolved_pi = Path(pi_models_path).expanduser() if pi_models_path else (user_home / ".pi" / "agent" / "models.json")

    catalog_data: dict[str, Any] = {"path": str(resolved_catalog), "exists": resolved_catalog.is_file(), "model_ids": [], "models": {}}
    if resolved_catalog.is_file():
        catalog = load_model_catalog(resolved_catalog)
        catalog_data["model_ids"] = [m.id for m in catalog.models]
        for model in catalog.models:
            entry: dict[str, Any] = {
                "modality": str(model.modality),
                "engine": model.engine,
                "context_size": model.engine_config.get("context_size"),
                "working_context": model.engine_config.get("working_context"),
            }
            if model.modality in {Modality.LLM, Modality.VLM}:
                caps = client_model_capabilities(model)
                entry.update({
                    "expected_context_window": caps["contextWindow"],
                    "expected_max_tokens": caps["maxTokens"],
                    "expected_reasoning": caps["reasoning"],
                    "expected_input": caps["input"],
                })
            catalog_data["models"][model.id] = entry

    pi_data: dict[str, Any] = {
        "path": str(resolved_pi),
        "exists": resolved_pi.is_file(),
        "tarmac_present": False,
        "tarmac_base_url": None,
        "tarmac_models_valid": True,
        "tarmac_models": {},
        "other_providers": {},
    }
    if resolved_pi.is_file():
        doc = json.loads(resolved_pi.read_text(encoding="utf-8"))
        providers = doc.get("providers") if isinstance(doc, dict) else {}
        if isinstance(providers, dict):
            for name, provider in providers.items():
                if not isinstance(provider, dict):
                    continue
                if name == "tarmac":
                    pi_data["tarmac_present"] = True
                    pi_data["tarmac_base_url"] = provider.get("baseUrl")
                    raw_tarmac_models = provider.get("models")
                    if not isinstance(raw_tarmac_models, list):
                        pi_data["tarmac_models_valid"] = False
                        continue
                    for row in raw_tarmac_models:
                        if isinstance(row, dict) and isinstance(row.get("id"), str):
                            pi_data["tarmac_models"][row["id"]] = {
                                "name": row.get("name"),
                                "input": row.get("input"),
                                "contextWindow": row.get("contextWindow"),
                                "maxTokens": row.get("maxTokens"),
                                "reasoning": row.get("reasoning") if "reasoning" in row else None,
                            }
                else:
                    raw_models = provider.get("models")
                    model_ids = [
                        row["id"] for row in raw_models
                        if isinstance(row, dict) and isinstance(row.get("id"), str)
                    ] if isinstance(raw_models, list) else []
                    # Hash the full provider block without storing any API keys or secrets.
                    pi_data["other_providers"][name] = {
                        "sha256": _provider_digest(provider),
                        "model_count": len(model_ids),
                        "model_ids": model_ids,
                        "base_url": provider.get("baseUrl"),
                    }

    return ReleaseSnapshot(
        captured_at=datetime.now(UTC).isoformat(),
        catalog=catalog_data,
        pi_models=pi_data,
        app_signature=inspect_app_signature(app_path),
    )


def compare_release_snapshots(
    before: ReleaseSnapshot,
    after: ReleaseSnapshot,
    *,
    strict_signature: bool = False,
) -> SnapshotComparison:
    """Compare pre/post update snapshots, failing on config loss, overwrites, or parameter regressions."""
    errors: list[SnapshotFinding] = []
    warnings: list[SnapshotFinding] = []

    # 1. Catalog models.yaml checks
    if before.catalog.get("exists") and not after.catalog.get("exists"):
        errors.append(SnapshotFinding(
            area="catalog", code="catalog_missing", severity="error",
            message=f"Model catalog missing after update: {after.catalog.get('path')}.",
        ))
    else:
        before_models = before.catalog.get("models") or {}
        after_models = after.catalog.get("models") or {}
        for model_id, b_item in before_models.items():
            a_item = after_models.get(model_id)
            if a_item is None:
                errors.append(SnapshotFinding(
                    area="catalog", code="catalog_model_lost", severity="error", model_id=model_id,
                    before="present", after="missing",
                    message=f"Catalog model lost after update: {model_id}.",
                ))
                continue
            for field in ("expected_context_window", "expected_max_tokens"):
                b_val, a_val = b_item.get(field), a_item.get(field)
                if type(b_val) is int and (type(a_val) is not int or a_val < b_val):
                    errors.append(SnapshotFinding(
                        area="catalog", code=f"catalog_{field}_regressed", severity="error", model_id=model_id,
                        before=b_val, after=a_val,
                        message=f"Catalog {model_id}: {field} regressed ({b_val} -> {a_val}).",
                    ))
            if b_item.get("expected_reasoning") is True and a_item.get("expected_reasoning") is not True:
                errors.append(SnapshotFinding(
                    area="catalog", code="catalog_reasoning_regressed", severity="error", model_id=model_id,
                    before=True, after=a_item.get("expected_reasoning"),
                    message=f"Catalog {model_id}: reasoning capability regressed (True -> {a_item.get('expected_reasoning')!r}).",
                ))

    # 2. Pi models.json checks (tarmac + non-tarmac preservation)
    if before.pi_models.get("exists") and not after.pi_models.get("exists"):
        errors.append(SnapshotFinding(
            area="pi_models", code="pi_models_missing", severity="error",
            message=f"Pi models.json missing after update: {after.pi_models.get('path')}.",
        ))
    else:
        if before.pi_models.get("tarmac_present") and not after.pi_models.get("tarmac_present"):
            errors.append(SnapshotFinding(
                area="pi_models", code="tarmac_provider_lost", severity="error", provider="tarmac",
                message="Pi providers.tarmac was removed after update.",
            ))
        elif before.pi_models.get("tarmac_present") and after.pi_models.get("tarmac_present"):
            before_url = before.pi_models.get("tarmac_base_url")
            after_url = after.pi_models.get("tarmac_base_url")
            if before_url is not None and after_url != before_url:
                errors.append(SnapshotFinding(
                    area="pi_models", code="tarmac_base_url_changed", severity="error", provider="tarmac",
                    before=before_url, after=after_url,
                    message=f"Pi providers.tarmac.baseUrl changed or missing ({before_url!r} -> {after_url!r}).",
                ))
            if after.pi_models.get("tarmac_models_valid") is False:
                errors.append(SnapshotFinding(
                    area="pi_models", code="tarmac_models_invalid", severity="error", provider="tarmac",
                    before="list", after="invalid",
                    message="Pi providers.tarmac.models is invalid (expected a list).",
                ))

        before_other = before.pi_models.get("other_providers") or {}
        after_other = after.pi_models.get("other_providers") or {}
        for provider_name, b_prov in before_other.items():
            a_prov = after_other.get(provider_name)
            if a_prov is None:
                errors.append(SnapshotFinding(
                    area="pi_models", code="non_tarmac_provider_lost", severity="error", provider=provider_name,
                    before=b_prov.get("model_count"), after=0,
                    message=f"Non-Tarmac Pi provider {provider_name!r} was deleted/cleared after update.",
                ))
            elif a_prov.get("sha256") != b_prov.get("sha256"):
                errors.append(SnapshotFinding(
                    area="pi_models", code="non_tarmac_provider_modified", severity="error", provider=provider_name,
                    before=b_prov.get("sha256"), after=a_prov.get("sha256"),
                    message=f"Non-Tarmac Pi provider {provider_name!r} was unexpectedly overwritten/modified.",
                ))

        before_tarmac = before.pi_models.get("tarmac_models") or {}
        after_tarmac = after.pi_models.get("tarmac_models") or {}
        for model_id, b_m in before_tarmac.items():
            a_m = after_tarmac.get(model_id)
            if a_m is None:
                errors.append(SnapshotFinding(
                    area="pi_models", code="pi_model_lost", severity="error", model_id=model_id,
                    before="present", after="missing",
                    message=f"Pi Tarmac model lost after update: {model_id}.",
                ))
                continue
            for field in ("contextWindow", "maxTokens"):
                b_val, a_val = b_m.get(field), a_m.get(field)
                if type(b_val) is int and (type(a_val) is not int or a_val < b_val):
                    errors.append(SnapshotFinding(
                        area="pi_models", code=f"pi_{field}_regressed", severity="error", model_id=model_id,
                        before=b_val, after=a_val,
                        message=f"Pi {model_id}: {field} shrank/regressed ({b_val} -> {a_val}).",
                    ))
            if b_m.get("reasoning") is True and a_m.get("reasoning") is not True:
                errors.append(SnapshotFinding(
                    area="pi_models", code="pi_reasoning_regressed", severity="error", model_id=model_id,
                    before=True, after=a_m.get("reasoning"),
                    message=f"Pi {model_id}: reasoning flag regressed (True -> {a_m.get('reasoning')!r}).",
                ))
            b_input = b_m.get("input") or []
            a_input = a_m.get("input") or []
            if "image" in b_input and "image" not in a_input:
                errors.append(SnapshotFinding(
                    area="pi_models", code="pi_vision_lost", severity="error", model_id=model_id,
                    before=b_input, after=a_input,
                    message=f"Pi {model_id}: multimodal 'image' input capability was lost.",
                ))

    # 3. macOS .app bundle signature & Removable Volumes TCC invalidation check
    b_sig, a_sig = before.app_signature, after.app_signature
    if b_sig.exists and not a_sig.exists:
        errors.append(SnapshotFinding(
            area="app_signature", code="app_bundle_missing", severity="error",
            before=b_sig.path, after="missing",
            message=f"Application bundle missing after update: {a_sig.path}.",
        ))
    elif b_sig.exists and a_sig.exists:
        if b_sig.signed and not a_sig.signed:
            errors.append(SnapshotFinding(
                area="app_signature", code="app_unsigned", severity="error",
                before=b_sig.signature, after=None,
                message=f"{a_sig.path} is no longer code-signed after update.",
            ))
        if a_sig.adhoc and b_sig.cdhash and a_sig.cdhash and b_sig.cdhash != a_sig.cdhash:
            warnings.append(SnapshotFinding(
                area="app_signature", code="adhoc_cdhash_changed_tcc_warning", severity="warning",
                before=b_sig.cdhash, after=a_sig.cdhash,
                message=(
                    f"[WARNING] {a_sig.path} is ad-hoc signed and CDHash changed "
                    f"({b_sig.cdhash} -> {a_sig.cdhash}): macOS Removable Volumes (可移动宗卷) TCC "
                    "permission will be invalidated and must be re-granted for /Volumes access."
                ),
            ))
        elif b_sig.team_identifier and a_sig.team_identifier != b_sig.team_identifier:
            warnings.append(SnapshotFinding(
                area="app_signature", code="team_identifier_changed", severity="warning",
                before=b_sig.team_identifier, after=a_sig.team_identifier,
                message=(
                    f"[WARNING] {a_sig.path} TeamIdentifier changed "
                    f"({b_sig.team_identifier} -> {a_sig.team_identifier or 'not set'})."
                ),
            ))

    passed = (not errors) and not (
        strict_signature and any(warning.area == "app_signature" for warning in warnings)
    )
    return SnapshotComparison(passed=passed, errors=errors, warnings=warnings)
