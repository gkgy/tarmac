"""Gateway-level smart auto-routing backed by Laya-MLX System-One decisions."""

from __future__ import annotations

import logging
import math
import re
from dataclasses import dataclass
from ipaddress import IPv4Address, IPv4Network, ip_address, ip_network
from typing import Any, Literal
from urllib.parse import urlsplit

import httpx

from tarmac.core.scheduler import AdapterOperationError, MemoryLeaseScheduler
from tarmac.models import Modality, ModelSpec

logger = logging.getLogger(__name__)

DEFAULT_CLASSIFIER_MODEL = "laya-mlx-systemone"
DEFAULT_SWITCH_MIN_CONFIDENCE = 0.45
DEFAULT_CLASSIFIER_TIMEOUT_S = 1.0
MAX_CLASSIFY_CHARS = 1500

DEFAULT_INSTRUCTIONS = "判断用户请求更适合代码专精模型还是中文通用写作模型"
DEFAULT_CRITERIA: dict[str, str] = {
    "code": "编程、代码编写/调试/重构、报错排查、SQL/Shell/JSON/YAML脚本、算法与工程实现",
    "zh": "中文写作、润色、总结、翻译、通用问答、逻辑分析、日常对话",
}

_ROUTE_KEY_RE = re.compile(r"^[A-Za-z0-9._-]{1,32}$")
_MDNS_LOCAL_RE = re.compile(r"^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*\.local$")
_PRIVATE_IPV4_NETS = (
    ip_network("10.0.0.0/8"),
    ip_network("172.16.0.0/12"),
    IPv4Network((0xC0A80000, 16)),  # RFC 1918 16-bit private block
    ip_network("169.254.0.0/16"),
)

_ASCII_CODE_RE = re.compile(
    r"(?i)(?:```|\b(?:"
    r"python|javascript|typescript|rust|golang|java|cpp|bash|shell|zsh|sql|regex|json|yaml|"
    r"dockerfile|kubernetes|pytest|unittest|git|curl|fastapi|pydantic|asyncio|numpy|pandas|"
    r"traceback|exception|stacktrace|syntaxerror|typeerror|valueerror|keyerror|attributeerror|"
    r"segfault|nullpointer|errno|bug|debug|refactor|function|def|import|const|return|select"
    r")\b|c\+\+|error:)",
)
_ZH_CODE_RE = re.compile(
    r"(?:代码|编程|函数|脚本|报错|异常|堆栈|调试|重构|单测|单元测试|正则|算法|源码|编译|语法错误)"
)
_ZH_CHAR_RE = re.compile(r"[\u4e00-\u9fff]")


@dataclass(frozen=True)
class RouteDecision:
    target_model_id: str
    route_key: str
    reason: str
    confidence: float | None = None
    source: Literal["jev", "sticky", "fallback", "default", "tools"] = "jev"


def has_active_tools(tools: object, tool_choice: object = None) -> bool:
    """Return True when a chat request includes non-empty tools and does not disable them."""
    if not isinstance(tools, list) or not tools:
        return False
    return not (isinstance(tool_choice, str) and tool_choice.strip().casefold() == "none")


def extract_last_user_text(messages: list[dict[str, Any]]) -> str:
    """Safely extract text from the last user message (str or multimodal list)."""
    for message in reversed(messages):
        if not isinstance(message, dict) or message.get("role") != "user":
            continue
        content = message.get("content")
        if isinstance(content, str):
            text = content.strip()
            if text:
                return text
        elif isinstance(content, list):
            parts: list[str] = []
            for item in content:
                if isinstance(item, str) and item.strip():
                    parts.append(item.strip())
                elif isinstance(item, dict):
                    raw_text = item.get("text")
                    if isinstance(raw_text, str) and raw_text.strip():
                        parts.append(raw_text.strip())
            if parts:
                return "\n".join(parts)
    return ""


def _allowed_classifier_host(host: str | None) -> bool:
    if not host:
        return False
    lowered = host.casefold()
    if lowered == "localhost" or _MDNS_LOCAL_RE.fullmatch(lowered):
        return True
    try:
        addr = ip_address(host)
    except ValueError:
        return False
    if addr.is_loopback:
        return True
    if isinstance(addr, IPv4Address):
        return any(addr in net for net in _PRIVATE_IPV4_NETS)
    return False


def resolve_classifier_url(classifier: ModelSpec | None) -> str | None:
    """Resolve and validate the local/LAN base_url from the catalog classifier entry."""
    if classifier is None:
        return None
    raw = classifier.engine_config.get("base_url")
    if not isinstance(raw, str) or not raw.strip():
        return None
    try:
        parsed = urlsplit(raw.strip())
        port = parsed.port
    except ValueError:
        return None
    if (
        parsed.scheme not in {"http", "https"}
        or not _allowed_classifier_host(parsed.hostname)
        or (port is not None and port <= 0)
        or parsed.username is not None
        or parsed.password is not None
        or parsed.path not in {"", "/"}
        or parsed.query
        or parsed.fragment
    ):
        return None
    host = f"[{parsed.hostname}]" if ":" in (parsed.hostname or "") else parsed.hostname
    netloc = f"{host}:{port}" if port is not None else host
    return f"{parsed.scheme}://{netloc}"


def _finite_number(value: object, *, low: float, high: float, default: float) -> float:
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return default
    num = float(value)
    if not math.isfinite(num) or not low <= num <= high:
        return default
    return num


def _is_safe_header_token(value: str) -> bool:
    return bool(value) and value.isascii() and all(32 < ord(ch) < 127 for ch in value)


def _parse_targets(model: ModelSpec) -> tuple[dict[str, str], str, str, str | None]:
    cfg = model.engine_config
    raw_targets = cfg.get("targets")
    if not isinstance(raw_targets, dict) or not raw_targets:
        raise AdapterOperationError(f"{model.id}: auto_route requires a non-empty engine_config.targets mapping")
    targets: dict[str, str] = {}
    for key, target_id in raw_targets.items():
        if not isinstance(key, str) or not _ROUTE_KEY_RE.fullmatch(key):
            raise AdapterOperationError(
                f"{model.id}: auto_route target key {key!r} must match {_ROUTE_KEY_RE.pattern}"
            )
        if not isinstance(target_id, str) or not _is_safe_header_token(target_id.strip()):
            raise AdapterOperationError(f"{model.id}: auto_route target model ID {target_id!r} is invalid")
        targets[key] = target_id.strip()
    raw_default = cfg.get("default_target")
    if raw_default is not None:
        if not isinstance(raw_default, str) or not _is_safe_header_token(raw_default.strip()):
            raise AdapterOperationError(f"{model.id}: auto_route default_target {raw_default!r} is invalid")
        default_target = raw_default.strip()
    else:
        default_target = next(iter(targets.values()))
    default_key = next((key for key, target_id in targets.items() if target_id == default_target), "default")
    raw_tools_target = cfg.get("tools_target")
    tools_target: str | None = None
    if raw_tools_target is not None:
        if not isinstance(raw_tools_target, str) or not _is_safe_header_token(raw_tools_target.strip()):
            raise AdapterOperationError(f"{model.id}: auto_route tools_target {raw_tools_target!r} is invalid")
        tools_target = raw_tools_target.strip()
        if tools_target == model.id:
            raise AdapterOperationError(f"{model.id}: auto_route tools_target {tools_target!r} cannot reference itself")
    return targets, default_target, default_key, tools_target


def validate_auto_route_config(
    model: ModelSpec,
    models_by_id: dict[str, ModelSpec] | None = None,
) -> list[str]:
    """Validate targets, default_target, and optional tools_target for an auto_route model."""
    notes: list[str] = []
    cfg = model.engine_config
    raw_targets = cfg.get("targets")
    if not isinstance(raw_targets, dict) or not raw_targets:
        return ["Auto-route model has no configured targets."]

    def _check_ref(label: str, raw_value: object, *, seen: set[str] | None = None) -> None:
        if not isinstance(raw_value, str) or not _is_safe_header_token(raw_value.strip()):
            notes.append(f"Auto-route {label} entry is invalid.")
            return
        tid = raw_value.strip()
        if seen is not None:
            if tid in seen:
                return
            seen.add(tid)
        if tid == model.id:
            notes.append(f"Auto-route {label} cannot be another auto_route model: {tid}.")
            return
        if models_by_id is None:
            return
        target_spec = models_by_id.get(tid)
        if target_spec is None:
            notes.append(f"Auto-route {label} unavailable: {tid}.")
        elif target_spec.engine == "auto_route":
            notes.append(f"Auto-route {label} cannot be another auto_route model: {tid}.")
        elif target_spec.modality not in {Modality.LLM, Modality.VLM}:
            notes.append(f"Auto-route {label} must be a chat model: {tid}.")

    seen_targets: set[str] = set()
    for key, target_id in raw_targets.items():
        if not isinstance(key, str) or not _ROUTE_KEY_RE.fullmatch(key):
            notes.append("Auto-route target entry is invalid.")
            continue
        _check_ref("target", target_id, seen=seen_targets)

    raw_default = cfg.get("default_target")
    if raw_default is not None:
        _check_ref("default_target", raw_default, seen=seen_targets)

    raw_tools = cfg.get("tools_target")
    if raw_tools is not None:
        _check_ref("tools_target", raw_tools)

    return notes


def _loaded_target(targets: dict[str, str], loaded_ids: set[str]) -> tuple[str, str] | None:
    return next(((key, mid) for key, mid in targets.items() if mid in loaded_ids), None)


def fallback_classify(
    text: str,
    targets: dict[str, str],
    default_target: str,
    default_key: str,
    *,
    loaded_target: tuple[str, str] | None = None,
) -> RouteDecision:
    """Lightweight deterministic fallback when Laya-MLX is unreachable or errors out."""
    if text and ("code" in targets) and (_ASCII_CODE_RE.search(text) or _ZH_CODE_RE.search(text)):
        return RouteDecision(
            target_model_id=targets["code"],
            route_key="code",
            reason="fallback:code",
            source="fallback",
        )
    if text and ("zh" in targets) and _ZH_CHAR_RE.search(text):
        return RouteDecision(
            target_model_id=targets["zh"],
            route_key="zh",
            reason="fallback:zh",
            source="fallback",
        )
    if loaded_target is not None:
        return RouteDecision(
            target_model_id=loaded_target[1],
            route_key=loaded_target[0],
            reason=f"sticky:{loaded_target[0]}",
            source="sticky",
        )
    return RouteDecision(
        target_model_id=default_target,
        route_key=default_key,
        reason=f"fallback:{default_key}",
        source="fallback",
    )


def _parse_jev_choice(payload: object, targets: dict[str, str]) -> tuple[str, float] | None:
    if not isinstance(payload, dict):
        return None
    answers = payload.get("answers")
    if not isinstance(answers, dict):
        return None
    route = answers.get("route")
    if not isinstance(route, dict):
        return None
    choice = route.get("choice")
    if not isinstance(choice, str) or choice not in targets:
        return None
    raw_conf = route.get("confidence")
    if isinstance(raw_conf, bool) or not isinstance(raw_conf, (int, float)):
        probs = route.get("probabilities")
        raw_conf = probs.get(choice) if isinstance(probs, dict) else None
    if isinstance(raw_conf, bool) or not isinstance(raw_conf, (int, float)):
        return None
    conf = float(raw_conf)
    if not math.isfinite(conf):
        return None
    return choice, max(0.0, min(1.0, conf))


def _route_criteria(cfg: dict[str, Any], targets: dict[str, str]) -> dict[str, str]:
    custom = cfg.get("criteria")
    result: dict[str, str] = {}
    for key in targets:
        if isinstance(custom, dict) and isinstance(custom.get(key), str) and custom[key].strip():
            result[key] = custom[key].strip()
        else:
            result[key] = DEFAULT_CRITERIA.get(key, key)
    return result


async def resolve_auto_route(
    model: ModelSpec,
    messages: list[dict[str, Any]],
    scheduler: MemoryLeaseScheduler,
    *,
    tools: object = None,
    tool_choice: object = None,
) -> RouteDecision:
    """Resolve an auto_route virtual model into a concrete target model ID."""
    targets, default_target, default_key, tools_target = _parse_targets(model)
    config_errors = validate_auto_route_config(model, scheduler.models)
    if config_errors:
        raise AdapterOperationError(f"{model.id}: {'; '.join(config_errors)}")

    if tools_target is not None and has_active_tools(tools, tool_choice):
        return RouteDecision(
            target_model_id=tools_target,
            route_key="agent",
            reason="tools:agent",
            confidence=None,
            source="tools",
        )

    cfg = model.engine_config

    text = extract_last_user_text(messages)
    if not text:
        loaded_target = _loaded_target(targets, scheduler.loaded_model_ids())
        if loaded_target is not None:
            return RouteDecision(
                target_model_id=loaded_target[1],
                route_key=loaded_target[0],
                reason=f"sticky:{loaded_target[0]}",
                source="sticky",
            )
        return RouteDecision(
            target_model_id=default_target,
            route_key=default_key,
            reason=f"default:{default_key}",
            source="default",
        )

    classifier_id = cfg.get("classifier_model", DEFAULT_CLASSIFIER_MODEL)
    classifier = scheduler.models.get(classifier_id) if isinstance(classifier_id, str) else None
    base_url = resolve_classifier_url(classifier)
    if base_url is None:
        logger.warning(
            "Auto-route %s falling back to deterministic rules: classifier %r has no valid base_url",
            model.id, classifier_id,
        )
        return fallback_classify(
            text, targets, default_target, default_key,
            loaded_target=_loaded_target(targets, scheduler.loaded_model_ids()),
        )

    timeout_s = _finite_number(
        cfg.get("classifier_timeout_s"), low=0.05, high=30.0, default=DEFAULT_CLASSIFIER_TIMEOUT_S,
    )
    switch_min_confidence = _finite_number(
        cfg.get("switch_min_confidence"), low=0.0, high=1.0, default=DEFAULT_SWITCH_MIN_CONFIDENCE,
    )
    raw_instructions = cfg.get("instructions")
    instructions = (
        raw_instructions.strip()
        if isinstance(raw_instructions, str) and raw_instructions.strip()
        else DEFAULT_INSTRUCTIONS
    )
    raw_lang = cfg.get("lang")
    lang = raw_lang.strip() if isinstance(raw_lang, str) and raw_lang.strip() else "zh"

    request_body = {
        "state": {"user_request": text[:MAX_CLASSIFY_CHARS]},
        "questions": {
            "route": {
                "type": "choice",
                "instructions": instructions,
                "criteria": _route_criteria(cfg, targets),
            },
        },
        "lang": lang,
    }

    try:
        async with httpx.AsyncClient(
            trust_env=False,
            timeout=httpx.Timeout(timeout_s, connect=min(timeout_s, 1.0)),
        ) as client:
            response = await client.post(f"{base_url}/v1/systemone", json=request_body)
        if not response.is_success:
            raise AdapterOperationError(
                f"classifier returned HTTP {response.status_code}", upstream_status=response.status_code,
            )
        parsed = _parse_jev_choice(response.json(), targets)
        if parsed is None:
            raise ValueError("unexpected System-One choice payload")
    except (httpx.HTTPError, ValueError, AdapterOperationError) as exc:
        logger.warning(
            "Auto-route %s classifier call to %s/v1/systemone failed (%s: %s); falling back to rules",
            model.id, base_url, type(exc).__name__, exc,
        )
        # Re-sample loaded slots after the failed network call so fallback uses current residency.
        return fallback_classify(
            text, targets, default_target, default_key,
            loaded_target=_loaded_target(targets, scheduler.loaded_model_ids()),
        )

    # Re-sample loaded slots after awaiting Jev so concurrent swaps never trigger stale reverse eviction.
    loaded_ids = scheduler.loaded_model_ids()
    loaded_target = _loaded_target(targets, loaded_ids)
    choice, confidence = parsed
    chosen_model_id = targets[choice]

    if (
        chosen_model_id not in loaded_ids
        and loaded_target is not None
        and loaded_target[1] != chosen_model_id
        and confidence < switch_min_confidence
    ):
        return RouteDecision(
            target_model_id=loaded_target[1],
            route_key=loaded_target[0],
            reason=f"sticky:{loaded_target[0]}",
            confidence=confidence,
            source="sticky",
        )

    return RouteDecision(
        target_model_id=chosen_model_id,
        route_key=choice,
        reason=f"jev:{choice}:{confidence:.2f}",
        confidence=confidence,
        source="jev",
    )
