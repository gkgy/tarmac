import re
import unicodedata
from collections import Counter
from typing import Literal

BrandStyle = Literal["prefix", "base_first", "status_tag", "classic"]
STYLES = ("prefix", "base_first", "status_tag", "classic")
Badge = Literal["prefix_full", "plane_icon", "base_first", "classic", "status_tag"]
Verbosity = Literal["full", "compact", "ultra_short"]
BADGES = ("prefix_full", "plane_icon", "base_first", "classic", "status_tag")
LEVELS = ("full", "compact", "ultra_short")
ENGINES = {"llama_cpp": "llama.cpp", "omlx": "oMLX", "splash": "Splash", "strata": "Strata",
           "ollama": "Ollama", "lmstudio": "LM Studio", "laya_mlx": "Laya", "auto_route": "Auto"}


def cell_width(text):
    return sum(0 if ch == "\ufe0f" or unicodedata.combining(ch) else
               2 if ch == "✈" or unicodedata.east_asian_width(ch) in {"W", "F"} else 1 for ch in text)


def narrow_body(name, engine):
    body = f"{name}·{engine}"
    if cell_width("✈️ " + body) <= 18:
        return body
    family = re.search(
        r"(Qwen[\d.]+|Inkling2|MiniMax[- ]H3|Kimi|GLM[- ]?[\d.]*|Llama[- ]?[\d.]*|DeepSeek(?:[- ]?V[\d.]+)?)",
        name,
        re.IGNORECASE,
    )
    size = re.search(r"(?<![\d.])(\d+(?:\.\d+)?B)(?![a-z])", name, re.IGNORECASE)
    quant = re.search(r"(?<![a-z0-9])(SQ\d+|I?Q\d+(?:_[A-Z0-9]+)*|[48]b|bf16|f16)(?![a-z0-9])", name, re.IGNORECASE)
    family = family[0] if family else re.split(r"[- ·_]", name)[0]
    family = re.sub("qwen", "Qw", family, flags=re.IGNORECASE).replace("Inkling2", "Ink2")
    family = re.sub(r"deepseek(?:[- ]?v)?", "DS", family, flags=re.IGNORECASE)
    engine = {"Splash": "Spl", "Strata": "Str", "PolyStrata": "Str", "LM Studio": "LM", "llama": "cpp",
              "llama.cpp": "cpp", "Ollama": "Oll"}.get(engine, engine)
    size = "-" + size[1].upper() if size else ""
    quant = " " + quant[1] if quant else ""
    tail = size + quant + "·" + engine
    if cell_width(tail) > 11:
        engine = {"oMLX": "MLX"}.get(engine, engine[:3])
        tail = size + quant + "·" + engine
    if family.startswith("Qw") and cell_width(family + tail) > 15:
        family = family.replace("Qw", "Q", 1)
    while len(family) > 1 and cell_width(family + tail) > 15:
        family = family[:-1]
    return family + tail


def label(model, style, verbosity="full", custom=None, *, fit=True):
    engine = ENGINES.get(model.engine, model.engine)
    parts = [p.strip() for p in model.name.removesuffix(" 〔Tarmac〕").split(" · ")]
    if len(parts) > 1 and parts[-1].casefold() in {engine.casefold(), "polystrata"}:
        engine = parts.pop()
    name = " · ".join(parts) or model.id
    if model.quantization and model.quantization.casefold() not in name.casefold():
        name += " · " + model.quantization
    elif len(parts) == 1 and not model.quantization:
        quant = re.search(r"(?:[-_ ])(Q\d(?:_[A-Z0-9]+)*|\d+[- ]?bit|bf16)(?:$|[- ])", model.id, re.IGNORECASE)
        if quant and quant[1].lower() not in name.lower():
            name += " · " + quant[1]
    if verbosity != "full":
        name = re.sub(r"标准版|standard edition", "", name, flags=re.IGNORECASE)
        name = re.sub(r"无限制|Uncensored|abliterated", "U" if verbosity == "compact" else "", name, flags=re.IGNORECASE)
        name = re.sub(r"(?:MLX[ -]*)?(4|8)[ -]?bit", r"\1b", name, flags=re.IGNORECASE)
        name = re.sub(r"\b(Q[468])_(?:K(?:_[MSL])?|0)\b", r"\1", name, flags=re.IGNORECASE)
        name = re.sub(r"(Qwen[\d.]+)[ -]+(\d+[Bb])", r"\1-\2", name, flags=re.IGNORECASE)
        engine = "llama" if engine == "llama.cpp" else engine
        name = " ".join(name.split()).strip(" ·-")
    separator = " · "
    if verbosity == "ultra_short":
        name = re.sub(r"(\d+B)-A\d+B", r"\1", name, flags=re.IGNORECASE)
        name = re.sub(r"Inkling[ -]+2(?:[ -]+Mini)?", "Inkling2", name, flags=re.IGNORECASE)
        name = re.sub(r"SQ-(\d+)", r"SQ\1", name, flags=re.IGNORECASE)
        name = " ".join(name.replace("·", " ").split())
        separator = "·"
    if custom:
        name = custom
    body = name if custom else f"{name}{separator}{engine}"
    match style:
        case "prefix" | "prefix_full": return f"〔✈️ Tarmac〕{body}"
        case "plane_icon":
            if verbosity == "ultra_short" and not custom and fit:
                body = narrow_body(name, engine)
            return f"✈️ {body}"
        case "base_first": return f"{name} 〔✈️ Tarmac · {engine}〕"
        case "status_tag":
            state = "📌常驻" if model.policy == "pinned_coop" or model.tier == "micro" else "⚡按需"
            return f"{name} 〔Tarmac｜{engine} {state}〕"
        case _: return f"{body} 〔Tarmac〕"


def names(catalog, style, verbosity="full", custom=None):
    values = {m.id: label(m, style, verbosity, (custom or {}).get(m.id)) for m in catalog.models}
    counts = Counter(values.values())
    reserved = {m.id for m in catalog.models} | {a for m in catalog.models for a in m.engine_config.get("client_aliases", [])}
    return {k: v if counts[v] == 1 and v not in reserved else f"{v} [{k}]" for k, v in values.items()}


def published(catalog, config):
    return names(catalog, config.badge_style or config.branding_style, config.verbosity, config.custom_aliases)


def aliases(catalog, config=None):
    models = {m.id: m for m in catalog.models}
    result = {f"{m.name} 〔Tarmac〕": m for m in catalog.models}
    custom = config.custom_aliases if config else {}
    for style in BADGES:
        for level in LEVELS:
            for overrides in ([{}, custom] if custom else [{}]):
                display = names(catalog, style, level, overrides)
                result.update({display[m.id]: m for m in catalog.models})
    if config:
        result.update({a: models[k] for a, k in config.naming_history.items() if k in models})
    result.update({label(m, "plane_icon", "ultra_short", fit=False): m for m in catalog.models})
    result.update({a: models[k] for k, a in custom.items() if k in models})
    result.update({a: m for m in catalog.models for a in m.engine_config.get("client_aliases", [])})
    result.update(models)
    return result
