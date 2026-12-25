"""Single source of truth for model capabilities, request defaults, and client sync budgets."""

import re

from tarmac.models import InvokeRequest, Modality, ModelCatalog, ModelSpec

OPENAI_BASE_URL = "http://127.0.0.1:19000/v1"
DEFAULT_CONTEXT_WINDOW = 32768
DEFAULT_MEDIUM_MAX_TOKENS = 8192
DEFAULT_LARGE_MAX_TOKENS = 16384
LARGE_CONTEXT_THRESHOLD = 65536

_REASONING_MODEL_PATTERN = re.compile(
    r"(?:^|[^a-z0-9])("
    r"qwen\s*[34](?:\.\d+)?|qwq|flash-?next|kimi-?k2(?:\.\d+)?-?thinking|inkling-?2|deepseek-?r1"
    r")(?:$|[^a-z0-9])",
    re.IGNORECASE,
)


def chat_models(catalog: ModelCatalog) -> list[ModelSpec]:
    """Return all chat-capable (LLM/VLM) models from a catalog."""
    return [model for model in catalog.models if model.modality in {Modality.LLM, Modality.VLM}]


def _positive_int(value: object) -> int | None:
    return value if type(value) is int and value > 0 else None


def _request_defaults(cfg: dict) -> dict:
    raw = cfg.get("request_defaults")
    return dict(raw) if isinstance(raw, dict) else {}


def context_window(model: ModelSpec) -> int:
    """Return the model's real configured context window without artificial shrinkage."""
    cfg = model.engine_config
    return (
        _positive_int(cfg.get("context_size"))
        or _positive_int(cfg.get("working_context"))
        or DEFAULT_CONTEXT_WINDOW
    )


def client_max_tokens(model: ModelSpec, context: int | None = None) -> int:
    """Compute a safe, scale-appropriate client maxTokens ceiling, honoring explicit overrides."""
    ctx = context if _positive_int(context) else context_window(model)
    cfg = model.engine_config
    for key in ("client_max_tokens", "max_output_tokens", "max_tokens"):
        override = _positive_int(cfg.get(key))
        if override is not None:
            return min(override, ctx)
    if ctx >= LARGE_CONTEXT_THRESHOLD:
        scale_default = DEFAULT_LARGE_MAX_TOKENS
    elif ctx >= DEFAULT_CONTEXT_WINDOW:
        scale_default = DEFAULT_MEDIUM_MAX_TOKENS
    else:
        scale_default = max(1, ctx // 4)
    request_default = _positive_int(_request_defaults(cfg).get("max_tokens"))
    candidate = max(scale_default, request_default) if request_default is not None else scale_default
    return min(candidate, ctx)


def supports_reasoning(model: ModelSpec) -> bool:
    """Determine whether a chat model supports thinking/reasoning output."""
    cfg = model.engine_config
    explicit = cfg.get("reasoning")
    if isinstance(explicit, bool):
        return explicit
    tags = {str(tag).casefold() for tag in model.tags}
    if "no-reasoning" in tags:
        return False
    if "reasoning" in tags:
        return True
    extra_args = cfg.get("extra_args")
    if isinstance(extra_args, list) and any(
        isinstance(arg, str) and (arg == "--reasoning-format" or arg.startswith("--reasoning-format="))
        for arg in extra_args
    ):
        return True
    haystack = " ".join(
        str(part) for part in (model.id, model.name, cfg.get("remote_model", "")) if part
    )
    return bool(_REASONING_MODEL_PATTERN.search(haystack))


def client_model_capabilities(model: ModelSpec) -> dict[str, object]:
    """Single source of truth for Pi / Harness model capability fields."""
    ctx = context_window(model)
    return {
        "input": ["text", "image"] if model.modality == Modality.VLM else ["text"],
        "contextWindow": ctx,
        "maxTokens": client_max_tokens(model, ctx),
        "reasoning": supports_reasoning(model),
    }


def recommendation(model: ModelSpec, pressure: str = "normal") -> dict:
    cfg = model.engine_config
    window = cfg.get("context_size")
    working = cfg.get("working_context", window)
    defaults = _request_defaults(cfg)
    if working and pressure in {"warn", "critical"}:
        working = min(working, 32768)
        if "max_tokens" in defaults:
            defaults["max_tokens"] = min(defaults["max_tokens"], 2048)
    return {
        "model": model.id, "name": model.name, "engine": model.engine, "modality": model.modality,
        "normal_context": cfg.get("working_context", window), "observed_tokens": cfg.get("observed_tokens"),
        "context_limit": window, "working_context": working,
        "input_target": working - defaults["max_tokens"] if working and "max_tokens" in defaults else None,
        "defaults": defaults, "est_ram_gb": model.est_ram_gb, "idle_ttl_sec": model.idle_ttl_sec,
        "reasoning": supports_reasoning(model),
        "client_max_tokens": client_max_tokens(model),
    }


def apply_defaults(request: InvokeRequest, defaults: dict) -> InvokeRequest:
    missing = {k: v for k, v in defaults.items() if request.payload.get(k) is None}
    if request.payload.get("max_completion_tokens") is not None:
        missing.pop("max_tokens", None)
    if not missing:
        return request
    return request.model_copy(update={"payload": request.payload | missing})
