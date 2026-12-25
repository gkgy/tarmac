import json
from pathlib import Path

import pytest
from typer.testing import CliRunner

from tarmac import cli
from tarmac.config import load_model_catalog
from tarmac.core import upgrades
from tarmac.core.parameters import client_model_capabilities
from tarmac.models import Modality, ModelCatalog, ModelSpec, ResidencyTier
from tarmac.registry import connect, consistency

REPO_MODELS_YAML = Path(__file__).resolve().parents[1] / "config/models.yaml"


def _spec(
    model_id: str,
    *,
    name: str | None = None,
    modality: Modality = Modality.LLM,
    engine: str = "splash",
    engine_config: dict | None = None,
    tags: list[str] | None = None,
    source: str | None = None,
) -> ModelSpec:
    return ModelSpec(
        id=model_id,
        name=name or model_id,
        modality=modality,
        engine=engine,
        path=Path("/tmp/model"),
        est_ram_gb=12.0,
        tier=ResidencyTier.WARM,
        tags=tags or [],
        source=source,
        engine_config=engine_config or {},
    )


def test_pi_entries_align_real_context_max_tokens_and_reasoning():
    catalog = load_model_catalog(REPO_MODELS_YAML)
    models = {item["id"]: item for item in connect._pi_entries(catalog)["providers"]["models"]}

    assert models["splash-qwen4-35b-a3b-q6k"]["contextWindow"] == 131072
    assert models["splash-qwen4-35b-a3b-q6k"]["maxTokens"] == 16384
    assert models["splash-qwen4-35b-a3b-q6k"]["reasoning"] is True
    assert models["splash-qwen4-35b-a3b-q6k"]["input"] == ["text", "image"]

    assert models["splash-qwen3.8-27b-q8"]["contextWindow"] == 131072
    assert models["splash-qwen3.8-27b-q8"]["maxTokens"] == 16384
    assert models["splash-qwen3.8-27b-q8"]["reasoning"] is True

    assert models["qwen-flash-next-splash"]["contextWindow"] == 204800
    assert models["qwen-flash-next-splash"]["maxTokens"] == 16384
    assert models["qwen-flash-next-splash"]["reasoning"] is True

    assert models["kimi-linear-uncensored"]["contextWindow"] == 131072
    assert models["kimi-linear-uncensored"]["maxTokens"] == 16384
    assert models["kimi-linear-uncensored"]["reasoning"] is False

    assert models["qwen3.8-flash-next-q2_0"]["contextWindow"] == 65536
    assert models["qwen3.8-flash-next-q2_0"]["maxTokens"] == 16384
    assert models["qwen3.8-flash-next-q2_0"]["reasoning"] is True

    assert models["inkling-2-mini-strata"]["contextWindow"] == 40960
    assert models["inkling-2-mini-strata"]["maxTokens"] == 8192
    assert models["inkling-2-mini-strata"]["reasoning"] is True


def test_capabilities_ignore_shrunken_working_context_and_honor_explicit_overrides():
    # Mirrors pre-fix ~/.tarmac/models.yaml where working_context & request_defaults were shrunk.
    shrunken_cfg_model = _spec(
        "splash-qwen4-35b-a3b-q6k",
        name="Qwen4 35B-A3B · Splash",
        modality=Modality.VLM,
        engine_config={
            "context_size": 131072,
            "working_context": 65536,
            "request_defaults": {"max_tokens": 4096},
        },
    )
    assert client_model_capabilities(shrunken_cfg_model) == {
        "input": ["text", "image"],
        "contextWindow": 131072,
        "maxTokens": 16384,
        "reasoning": True,
    }

    # Explicit catalog override can raise or lower maxTokens (clamped to contextWindow) and disable reasoning.
    overridden = _spec(
        "custom-qwen4-fast",
        engine_config={"context_size": 16384, "client_max_tokens": 24000, "reasoning": False},
    )
    assert client_model_capabilities(overridden) == {
        "input": ["text"],
        "contextWindow": 16384,
        "maxTokens": 16384,
        "reasoning": False,
    }

    non_reasoning = _spec(
        "gguf-qwen2.5-coder-0.5b-instruct-q8_0",
        name="qwen2.5-coder-0.5b-instruct-q8_0",
        engine="llama_cpp",
        engine_config={"context_size": 8192},
    )
    assert client_model_capabilities(non_reasoning) == {
        "input": ["text"],
        "contextWindow": 8192,
        "maxTokens": 2048,
        "reasoning": False,
    }

    # Negative heuristic for Kimi Linear / Instruct without explicit reasoning key,
    # and null request_defaults safety.
    kimi_linear_no_flag = _spec(
        "kimi-linear-uncensored",
        name="Kimi Linear 48B-A3B Instruct",
        engine="llama_cpp",
        engine_config={"context_size": 131072, "request_defaults": None},
    )
    assert client_model_capabilities(kimi_linear_no_flag) == {
        "input": ["text"],
        "contextWindow": 131072,
        "maxTokens": 16384,
        "reasoning": False,
    }

    # Positive heuristic for explicit Kimi thinking variant.
    kimi_thinking = _spec(
        "kimi-k2.5-thinking",
        name="Kimi K2.5 Thinking",
        engine="llama_cpp",
        engine_config={"context_size": 131072},
    )
    assert client_model_capabilities(kimi_thinking)["reasoning"] is True


def test_drift_detector_red_on_shrunken_production_snapshot_and_green_after_sync(tmp_path):
    catalog = load_model_catalog(REPO_MODELS_YAML)
    home = tmp_path / "home"
    pi_models = home / ".pi" / "agent" / "models.json"
    pi_models.parent.mkdir(parents=True)

    # Red Check: reproduce the exact production drift (64K/4K, 48K/4K, 32K/2K, missing reasoning, missing model, wrong baseUrl).
    drifted_doc = {
        "providers": {
            "tarmac": {
                "api": "openai-completions",
                "baseUrl": "http://127.0.0.1:19001/v1",
                "apiKey": "tarmac-local",
                "models": [
                    {
                        "id": "splash-qwen4-35b-a3b-q6k",
                        "name": "Qwen4",
                        "input": ["text", "image"],
                        "contextWindow": 65536,
                        "maxTokens": 4096,
                    },
                    {
                        "id": "splash-qwen3.8-27b-q8",
                        "name": "Qwen3.8",
                        "input": ["text", "image"],
                        "contextWindow": 49152,
                        "maxTokens": 4096,
                    },
                    {
                        "id": "qwen-flash-next-splash",
                        "name": "Flash-Next",
                        "input": ["text", "image"],
                        "contextWindow": 32768,
                        "maxTokens": 2048,
                    },
                ],
            },
            "magpie": {
                "baseUrl": "http://127.0.0.1:3425/v1",
                "apiKey": "SECRET_MAGPIE_KEY",
                "models": [{"id": "codex/gpt-6.2-sol", "reasoning": True}],
            },
        }
    }
    pi_models.write_text(json.dumps(drifted_doc), encoding="utf-8")

    red = consistency.check_pi_models_consistency(home, catalog)
    assert red.registered is True
    assert red.consistent is False
    drift_keys = {(d.model_id, d.field) for d in red.drifts}
    assert (None, "baseUrl") in drift_keys
    assert ("splash-qwen4-35b-a3b-q6k", "contextWindow") in drift_keys
    assert ("splash-qwen4-35b-a3b-q6k", "maxTokens") in drift_keys
    assert ("splash-qwen4-35b-a3b-q6k", "reasoning") in drift_keys
    assert ("splash-qwen3.8-27b-q8", "contextWindow") in drift_keys
    assert ("qwen-flash-next-splash", "contextWindow") in drift_keys
    assert ("qwen-flash-next-splash", "maxTokens") in drift_keys
    assert ("kimi-linear-uncensored", "model") in drift_keys

    # Green Check: apply sync and confirm zero errors + magpie preserved untouched.
    connect.apply_pi_connection(home, catalog)
    green = consistency.check_pi_models_consistency(home, catalog)
    assert green.registered is True
    assert green.consistent is True
    assert green.drifts == []
    assert json.loads(pi_models.read_text(encoding="utf-8"))["providers"]["magpie"] == drifted_doc["providers"]["magpie"]


def test_strata_engine_config_context_mismatch_warning(tmp_path):
    strata_cfg = tmp_path / "strata-inkling.json"
    strata_cfg.write_text(json.dumps({"args": ["--native", "m.strata", "--max-context", "40960"]}), encoding="utf-8")
    model = _spec(
        "inkling-2-mini-strata",
        modality=Modality.VLM,
        engine="strata",
        engine_config={"context_size": 32768, "config_file": str(strata_cfg), "reasoning": True},
    )
    catalog = ModelCatalog(models=[model])
    home = tmp_path / "home"
    connect.apply_pi_connection(home, catalog)

    report = consistency.check_pi_models_consistency(home, catalog, check_engine_configs=True)
    assert report.consistent is True  # engine_context mismatch is a warning, Pi matches catalog
    assert any(d.field == "engine_context" and d.severity == "warning" and d.expected == 40960 for d in report.drifts)


def test_apply_pi_connection_fails_and_rolls_back_if_post_sync_check_fails(tmp_path, monkeypatch):
    catalog = ModelCatalog(models=[_spec("splash-qwen4-35b-a3b-q6k", engine_config={"context_size": 131072})])
    home = tmp_path / "home"
    pi_models = home / ".pi" / "agent" / "models.json"
    pi_models.parent.mkdir(parents=True)
    original = json.dumps({"providers": {"original": {"baseUrl": "https://example.test", "models": []}}})
    pi_models.write_text(original, encoding="utf-8")

    # Simulate a generator regression that emits a shrunken contextWindow and drops reasoning.
    real_pi_entries = connect._pi_entries

    def regressed_entries(cat: ModelCatalog) -> dict[str, dict]:
        entries = real_pi_entries(cat)
        for row in entries["providers"]["models"]:
            row["contextWindow"] = 65536
            row.pop("reasoning", None)
        return entries

    monkeypatch.setattr(connect, "_pi_entries", regressed_entries)
    with pytest.raises(connect.ConnectError, match="Post-sync Pi model consistency check failed"):
        connect.apply_pi_connection(home, catalog)
    assert pi_models.read_text(encoding="utf-8") == original


def test_release_snapshot_detects_config_loss_overwrite_regression_and_adhoc_cdhash_warning(tmp_path, monkeypatch):
    home = tmp_path / "home"
    catalog_path = tmp_path / "models.yaml"
    catalog_path.write_text(REPO_MODELS_YAML.read_text(encoding="utf-8"), encoding="utf-8")
    catalog = load_model_catalog(catalog_path)

    pi_models = home / ".pi" / "agent" / "models.json"
    pi_models.parent.mkdir(parents=True)
    pi_models.write_text(
        json.dumps({
            "providers": {
                "magpie": {
                    "baseUrl": "http://127.0.0.1:3425/v1",
                    "apiKey": "TOP_SECRET_MAGPIE_TOKEN",
                    "models": [{"id": "codex/gpt-6.2-sol", "contextWindow": 500000, "reasoning": True}],
                }
            }
        }),
        encoding="utf-8",
    )
    connect.apply_pi_connection(home, catalog)

    fake_app = tmp_path / "Tarmac.app"
    fake_app.mkdir()

    sig_before = consistency.AppSignatureInfo(
        path=str(fake_app), exists=True, signed=True, adhoc=True,
        signature="adhoc", cdhash="aaaa1111bbbb2222", team_identifier=None, identifier="local.tarmac.launcher",
    )
    monkeypatch.setattr(consistency, "inspect_app_signature", lambda _p: sig_before)
    before = consistency.capture_release_snapshot(
        catalog_path=catalog_path, pi_models_path=pi_models, app_path=fake_app, home=home,
    )
    # Secrets from non-Tarmac providers must never appear in the snapshot payload.
    assert "TOP_SECRET_MAGPIE_TOKEN" not in before.model_dump_json()
    assert "magpie" in before.pi_models["other_providers"]

    # Case 1: Identical state -> PASS with zero warnings.
    same = consistency.compare_release_snapshots(before, before)
    assert same.passed is True and same.errors == [] and same.warnings == []

    # Case 2: Ad-hoc CDHash changes (e.g. rebuilt Tarmac.app) -> prominent TCC warning, still passes config check.
    sig_after_rebuilt = sig_before.model_copy(update={"cdhash": "cccc3333dddd4444"})
    monkeypatch.setattr(consistency, "inspect_app_signature", lambda _p: sig_after_rebuilt)
    after_rebuilt = consistency.capture_release_snapshot(
        catalog_path=catalog_path, pi_models_path=pi_models, app_path=fake_app, home=home,
    )
    cmp_rebuilt = consistency.compare_release_snapshots(before, after_rebuilt)
    assert cmp_rebuilt.passed is True
    assert len(cmp_rebuilt.warnings) == 1
    assert cmp_rebuilt.warnings[0].code == "adhoc_cdhash_changed_tcc_warning"
    assert "可移动宗卷" in cmp_rebuilt.warnings[0].message
    assert "aaaa1111bbbb2222" in cmp_rebuilt.warnings[0].message
    assert "cccc3333dddd4444" in cmp_rebuilt.warnings[0].message

    # Case 3: Regression (param shrinkage + reasoning dropped + non-Tarmac provider cleared + catalog model lost).
    bad_pi = json.loads(pi_models.read_text(encoding="utf-8"))
    bad_pi["providers"].pop("magpie")
    for row in bad_pi["providers"]["tarmac"]["models"]:
        if row["id"] == "splash-qwen4-35b-a3b-q6k":
            row["contextWindow"] = 65536
            row["maxTokens"] = 4096
            row.pop("reasoning", None)
    bad_pi["providers"]["tarmac"]["models"] = [
        row for row in bad_pi["providers"]["tarmac"]["models"] if row["id"] != "qwen-flash-next-splash"
    ]
    pi_models.write_text(json.dumps(bad_pi), encoding="utf-8")

    # Drop a model from catalog as well.
    shrunk_catalog_yaml = "\n".join(
        line for line in catalog_path.read_text(encoding="utf-8").splitlines()
    ).replace("- id: kimi-linear-uncensored", "- id: kimi-linear-renamed")
    catalog_path.write_text(shrunk_catalog_yaml, encoding="utf-8")

    after_bad = consistency.capture_release_snapshot(
        catalog_path=catalog_path, pi_models_path=pi_models, app_path=fake_app, home=home,
    )
    cmp_bad = consistency.compare_release_snapshots(before, after_bad)
    assert cmp_bad.passed is False
    codes = {(err.code, err.model_id, err.provider) for err in cmp_bad.errors}
    assert ("non_tarmac_provider_lost", None, "magpie") in codes
    assert ("pi_model_lost", "qwen-flash-next-splash", None) in codes
    assert ("pi_contextWindow_regressed", "splash-qwen4-35b-a3b-q6k", None) in codes
    assert ("pi_maxTokens_regressed", "splash-qwen4-35b-a3b-q6k", None) in codes
    assert ("pi_reasoning_regressed", "splash-qwen4-35b-a3b-q6k", None) in codes
    assert ("catalog_model_lost", "kimi-linear-uncensored", None) in codes

    # CLI exit code gate: `tarmac snapshot compare` exits non-zero on regression, and exits non-zero on --strict-signature.
    before_file = tmp_path / "before.json"
    after_rebuilt_file = tmp_path / "after_rebuilt.json"
    after_bad_file = tmp_path / "after_bad.json"
    before_file.write_text(before.model_dump_json(), encoding="utf-8")
    after_rebuilt_file.write_text(after_rebuilt.model_dump_json(), encoding="utf-8")
    after_bad_file.write_text(after_bad.model_dump_json(), encoding="utf-8")

    runner = CliRunner()
    res_bad = runner.invoke(cli.app, ["snapshot", "compare", str(before_file), "--after", str(after_bad_file)])
    assert res_bad.exit_code == 1
    assert "non_tarmac" in res_bad.output.lower() or "magpie" in res_bad.output

    res_warn = runner.invoke(cli.app, ["snapshot", "compare", str(before_file), "--after", str(after_rebuilt_file)])
    assert res_warn.exit_code == 0
    assert "可移动宗卷" in res_warn.output

    res_strict = runner.invoke(
        cli.app,
        ["snapshot", "compare", str(before_file), "--after", str(after_rebuilt_file), "--strict-signature", "--json"],
    )
    assert res_strict.exit_code == 1
    strict_payload = json.loads(res_strict.output)
    assert strict_payload["passed"] is False
    assert any(w["code"] == "adhoc_cdhash_changed_tcc_warning" for w in strict_payload["warnings"])


def test_snapshot_catches_tarmac_base_url_drift_and_corrupted_null_models(tmp_path, monkeypatch):
    home = tmp_path / "home"
    catalog_path = tmp_path / "models.yaml"
    catalog_path.write_text(REPO_MODELS_YAML.read_text(encoding="utf-8"), encoding="utf-8")
    catalog = load_model_catalog(catalog_path)

    pi_models = home / ".pi" / "agent" / "models.json"
    connect.apply_pi_connection(home, catalog)

    fake_app = tmp_path / "Tarmac.app"
    fake_app.mkdir()
    sig = consistency.AppSignatureInfo(
        path=str(fake_app), exists=True, signed=True, adhoc=True,
        signature="adhoc", cdhash="aaaa1111", team_identifier=None, identifier="local.tarmac.launcher",
    )
    monkeypatch.setattr(consistency, "inspect_app_signature", lambda _p: sig)
    before = consistency.capture_release_snapshot(
        catalog_path=catalog_path, pi_models_path=pi_models, app_path=fake_app, home=home,
    )

    # 1. baseUrl changed -> blocked as error
    changed_url_doc = json.loads(pi_models.read_text(encoding="utf-8"))
    changed_url_doc["providers"]["tarmac"]["baseUrl"] = "http://127.0.0.1:29999/v1"
    pi_models.write_text(json.dumps(changed_url_doc), encoding="utf-8")
    after_changed_url = consistency.capture_release_snapshot(
        catalog_path=catalog_path, pi_models_path=pi_models, app_path=fake_app, home=home,
    )
    cmp_changed_url = consistency.compare_release_snapshots(before, after_changed_url)
    assert cmp_changed_url.passed is False
    assert any(e.code == "tarmac_base_url_changed" for e in cmp_changed_url.errors)

    # 2. baseUrl missing & tarmac.models corrupted to null -> no crash, both blocked as error
    corrupted_doc = json.loads(pi_models.read_text(encoding="utf-8"))
    corrupted_doc["providers"]["tarmac"].pop("baseUrl", None)
    corrupted_doc["providers"]["tarmac"]["models"] = None
    pi_models.write_text(json.dumps(corrupted_doc), encoding="utf-8")
    after_corrupted = consistency.capture_release_snapshot(
        catalog_path=catalog_path, pi_models_path=pi_models, app_path=fake_app, home=home,
    )
    cmp_corrupted = consistency.compare_release_snapshots(before, after_corrupted)
    assert cmp_corrupted.passed is False
    error_codes = {e.code for e in cmp_corrupted.errors}
    assert "tarmac_base_url_changed" in error_codes
    assert "tarmac_models_invalid" in error_codes


def test_sync_models_recovers_when_existing_tarmac_models_is_null(tmp_path):
    catalog = ModelCatalog(models=[_spec("splash-qwen4-35b-a3b-q6k", engine_config={"context_size": 131072})])
    home = tmp_path / "home"
    pi_models = home / ".pi" / "agent" / "models.json"
    pi_models.parent.mkdir(parents=True)
    pi_models.write_text(
        json.dumps({"providers": {"tarmac": {"baseUrl": "http://127.0.0.1:19000/v1", "models": None}}}),
        encoding="utf-8",
    )

    result = connect.apply_pi_connection(home, catalog, sync_models=True)
    assert result.backup_dir is not None
    repaired = json.loads(pi_models.read_text(encoding="utf-8"))["providers"]["tarmac"]["models"]
    assert len(repaired) == 1 and repaired[0]["id"] == "splash-qwen4-35b-a3b-q6k"


def test_parse_codesign_output():
    raw = """Executable=/Applications/Tarmac.app/Contents/MacOS/Tarmac
Identifier=local.tarmac.launcher
CodeDirectory v=20400 size=4366 flags=0x2(adhoc) hashes=130+3 location=embedded
CDHash=0c6d674f7559058969bcd0003f06cf12f8df94eb
Signature=adhoc
TeamIdentifier=not set
"""
    info = consistency.parse_codesign_output(raw, Path("/Applications/Tarmac.app"))
    assert info.exists is True
    assert info.signed is True
    assert info.adhoc is True
    assert info.cdhash == "0c6d674f7559058969bcd0003f06cf12f8df94eb"
    assert info.team_identifier is None
    assert info.identifier == "local.tarmac.launcher"


async def test_doctor_and_verify_config_end_to_end(config, tmp_path, monkeypatch):
    catalog = ModelCatalog(models=[
        _spec(
            "splash-qwen4-35b-a3b-q6k",
            name="Qwen4 35B-A3B · Splash",
            modality=Modality.VLM,
            engine_config={"context_size": 131072, "working_context": 131072, "reasoning": True},
        )
    ])
    home = tmp_path / "home"
    pi_models = home / ".pi" / "agent" / "models.json"
    pi_models.parent.mkdir(parents=True)
    pi_models.write_text(
        json.dumps({
            "providers": {
                "tarmac": {
                    "api": "openai-completions",
                    "baseUrl": "http://127.0.0.1:19000/v1",
                    "models": [
                        {
                            "id": "splash-qwen4-35b-a3b-q6k",
                            "input": ["text", "image"],
                            "contextWindow": 65536,
                            "maxTokens": 4096,
                        }
                    ],
                }
            }
        }),
        encoding="utf-8",
    )

    report = await upgrades.run_doctor(config, catalog, home=home)
    assert len(report.client_sync) == 1
    assert report.client_sync[0].client == "pi"
    assert report.client_sync[0].consistent is False
    assert {d.field for d in report.client_sync[0].drifts} == {"contextWindow", "maxTokens", "reasoning"}

    # CLI verify-config returns exit code 1 on drift, then 0 after sync.
    monkeypatch.setattr(Path, "home", lambda: home)
    monkeypatch.setattr(cli, "load_tarmac_config", lambda: config)
    monkeypatch.setattr(cli, "load_model_catalog", lambda _p=None: catalog)
    runner = CliRunner()

    res_fail = runner.invoke(cli.app, ["verify-config", "--no-check-engine-configs"])
    assert res_fail.exit_code == 1
    assert "FAIL" in res_fail.output
    assert "contextWindow shrunk" in res_fail.output

    connect.apply_pi_connection(home, catalog)
    res_pass = runner.invoke(cli.app, ["verify-config", "--no-check-engine-configs"])
    assert res_pass.exit_code == 0, res_pass.output
    assert "PASS" in res_pass.output

    report_after = await upgrades.run_doctor(config, catalog, home=home)
    assert report_after.client_sync[0].consistent is True
    assert report_after.client_sync[0].drifts == []
