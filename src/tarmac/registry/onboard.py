"""Discover local model assets without loading weights or running model-supplied code."""
import asyncio
import hashlib
import json
import os
import re
import shutil
from collections import defaultdict
from pathlib import Path

import httpx

from tarmac.config import mounted_volumes, recommended_memory
from tarmac.core.memory import GIB
from tarmac.registry.scanner import SKIP, scan_services

SOURCES = ("ollama", "lmstudio", "huggingface", "gguf", "splash", "strata")
SHARD = re.compile(r"(.+)-(\d{5})-of-(\d{5})\.gguf$", re.IGNORECASE)
QUANT = re.compile(r"(?:^|[-_. /])((?:I?Q\d+(?:_[A-Z0-9]+)*)|BF16|F16|F32|\d+[-_]?BIT|SQv?\d*[-_]\d+)(?=$|[-. /])", re.IGNORECASE)
WEIGHTS = {".gguf", ".safetensors", ".strata", ".bin"}


def metadata(path):
    try:
        if path.stat().st_size <= 4 * 1024**2:
            data = json.loads(path.read_bytes())
            return data if isinstance(data, dict) else {}
    except (OSError, ValueError, RecursionError):
        pass
    return {}


def weights_size(paths):
    try:
        files = {p.resolve(strict=True) for p in paths}
        sizes = [p.stat().st_size for p in files if p.is_file()]
        return sum(sizes) if len(sizes) == len(files) and all(sizes) else 0
    except OSError:
        return 0


def local_api(port, endpoint):
    try:
        with httpx.Client(trust_env=False, timeout=.7) as client:
            response = client.get(f"http://127.0.0.1:{port}{endpoint}")
            response.raise_for_status()
            body = response.json()
            return body if isinstance(body, dict) else {}
    except (httpx.HTTPError, ValueError):
        return {}


def modality(name, cfg):
    text = f"{name} {cfg.get('model_type', '')} {cfg.get('architectures', '')}".lower()
    for tokens, result in [(("ocr",), "ocr"), (("whisper", "asr", "speech-to-text"), "asr"),
                           (("tts", "text-to-speech"), "tts"), (("vision", "vlm", "-vl", "llava"), "vlm")]:
        if any(t in text for t in tokens):
            return result
    return "vlm" if "vision_config" in cfg else "llm"


def discover(*, sources=None, extra_paths=(), home=None, volumes=None, live=True, memory=None):
    selected = set(SOURCES if sources is None else sources)
    if unknown := selected.difference(SOURCES):
        raise ValueError(f"Unknown sources: {sorted(unknown)}")
    home = Path.home() if home is None else Path(home)
    volumes = mounted_volumes() if volumes is None else volumes
    memory = memory or recommended_memory()
    items = {}
    assemblies = set()
    known = {}
    inventory = {}
    warnings = []

    def add(source, name, path, size, fmt, engine, cfg=None, ec=None, quant=None, allocation="on_demand"):
        if source not in selected or not size:
            return
        cfg = cfg or {}
        ec = ec or {}
        path = path.resolve()
        key = (engine, str(path))
        if key in known:
            return
        identifier = re.sub(r"[^\w.-]+", "-", name.lower()).strip("-.")[:72] or "model"
        digest = hashlib.sha256(str(path).encode()).hexdigest()[:10]
        identifier = f"{source}-{identifier}-{digest}"
        estimate = max(.01, round(size / GIB * 1.12 + .25, 2))
        policy = "interactive"
        if source == "strata" and allocation == "coop_active" and estimate <= 3:
            allocation = policy = "pinned_coop"
        elif source == "strata":
            allocation = "on_demand"
        detected = QUANT.search(name)
        quant = quant or (detected[1].upper() if detected else None)
        kind = modality(name, cfg)
        if engine == "omlx":
            engine = {"ocr": "ocr", "asr": "faster_whisper", "tts": "qwen3_tts"}.get(kind, engine)
        item = {"id": identifier, "name": name, "source": source, "path": str(path), "bytes": size,
                    "format": fmt, "quantization": quant, "modality": kind, "engine": engine, "est_ram_gb": estimate,
                    "policy": policy, "allocation": allocation, "over_budget": estimate > memory.hard_budget_gb,
                    "engine_config": ec}
        known[key] = identifier
        items[identifier] = item

    remote = {}
    remote_sizes = {}
    services = scan_services(home / "Library/LaunchAgents") if "strata" in selected else []
    if live and selected.intersection({"strata", "splash"}):
        from tarmac.core.external import _probe_port, probe_targets
        from tarmac.core.process_probe import declared_engine_ports, process_snapshot
        ports, _ = probe_targets([])
        ports.update(declared_engine_ports())
        for service in services:
            if "strata" in service.label.lower():
                for port in service.ports:
                    ports.setdefault(port, "Strata")
        ports = {p: n for p, n in ports.items() if n.lower() in selected and n in {"Splash", "Strata"}}
        from tarmac.core.managed import managed_groups
        owners = process_snapshot(ports, managed_groups())
        ports = {p: n for p, n in ports.items() if p not in getattr(owners, "managed_ports", ())}
        async def observe():
            async with httpx.AsyncClient(trust_env=False, timeout=.6) as client:
                return await asyncio.gather(*(_probe_port(client, p, n, owners,
                    home / ".omlx/settings.json" if n == "Splash" else None) for p, n in ports.items()))
        for result in asyncio.run(observe()):
            if result.pid and result.listening and result.residency != "port_conflict":
                for name in result.models:
                    remote[(result.name.lower(), name)] = result.port
                    remote_sizes[(result.name.lower(), name)] = result.footprint_gb or 0

    roots = [home / "Models", home / "AI", *(v / "Models" for v in volumes), *map(Path, extra_paths)]
    if "ollama" in selected:
        models = Path(os.environ.get("OLLAMA_MODELS", home / ".ollama/models"))
        tags = local_api(11434, "/api/tags") if live else {}
        inventory["ollama"] = {"online": "models" in tags}
        seen = set()
        stores = [models, *(Path(extra).expanduser() / suffix for extra in extra_paths
                            for suffix in ("", "models", ".ollama/models"))]
        for store in dict.fromkeys(stores):
            for manifest in sorted((store / "manifests").glob("**/*")):
                if not manifest.is_file():
                    continue
                parts = manifest.relative_to(store / "manifests").parts
                if len(parts) < 3:
                    continue
                name = "/".join(parts[1:-1]).removeprefix("library/") + ":" + parts[-1]
                layers = metadata(manifest).get("layers", [])
                if not isinstance(layers, list) or not layers:
                    continue
                hashes = [x.get("digest", "") for x in layers if isinstance(x, dict)]
                if len(hashes) != len(layers) or not all(isinstance(h, str) and re.fullmatch(r"sha256:[a-f0-9]{64}", h) for h in hashes):
                    continue
                size = weights_size(store / "blobs" / h.replace(":", "-") for h in hashes)
                if size:
                    add("ollama", name, manifest, size, "manifest", "ollama", ec={"alias": name})
                    seen.add(name)
        for tag in tags.get("models", []):
            if isinstance(tag, dict) and isinstance(name := tag.get("name"), str) and name not in seen and isinstance(tag.get("size"), int) and tag["size"] > 0:
                add("ollama", name, models / "manifests" / hashlib.sha256(name.encode()).hexdigest(), tag["size"],
                    "api", "ollama", ec={"alias": name}, quant=(tag.get("details") or {}).get("quantization_level"))

    lm = home / ".lmstudio/models"
    if "lmstudio" in selected:
        data = local_api(1234, "/v1/models") if live else {}
        inventory["lmstudio"] = {"online": "data" in data, "models": [m["id"] for m in data.get("data", []) if isinstance(m, dict) and isinstance(m.get("id"), str)],
            "cli": shutil.which("lms") or (str(home / ".lmstudio/bin/lms") if (home / ".lmstudio/bin/lms").is_file() else None)}
    if "strata" in selected:
        inventory["strata"] = {"app": Path("/Applications/Strata.app").is_dir(),
            "launch_agents": [s.label for s in services if "strata" in s.label.lower()],
            "ports": sorted({p for (s, _), p in remote.items() if s == "strata"})}
    if "splash" in selected:
        inventory["splash"] = {"app": any(Path("/Applications", n).is_dir() for n in ("Splash.app", "Splash Local.app")), "cli": shutil.which("splash"),
            "ports": sorted({p for (s, _), p in remote.items() if s == "splash"})}
    configs = {}
    if "strata" in selected:
        for file in (home / ".local/share/strata/install").glob("*.json"):
            cfg = metadata(file)
            args = cfg.get("args")
            if isinstance(args, list) and "--native" in args:
                i = args.index("--native") + 1
                if i < len(args) and isinstance(args[i], str):
                    configs[Path(args[i]).expanduser().resolve()] = (file, cfg)
    hf = home / ".cache/huggingface/hub"
    extra_lm = [Path(extra).expanduser() for extra in extra_paths if
                selected == {"lmstudio"} or "lmstudio" in str(extra).lower() or "lm studio" in str(extra).lower()]
    scan_roots = [(lm, "lmstudio"), *((p, "lmstudio") for p in extra_lm), (hf, "huggingface"),
                  (home / ".cache/strata", "strata"), (home / ".local/share/splash-qwen", "splash"),
                  (home / ".splash/models", "splash"), (home / "Library/Application Support/Splash/models", "splash"),
                  *((v / "AI/PolyStrata-data/models", "strata") for v in volumes),
                  *((p.expanduser(), None) for p in roots)]
    for root, fixed in scan_roots:
        if fixed and fixed not in selected:
            continue
        if not root.is_dir():
            continue
        for directory, dirs, filenames in os.walk(root, onerror=lambda e: warnings.append(str(e))):
            path = Path(directory)
            dirs[:] = sorted(d for d in dirs if d not in SKIP | {"third_party", "build", "tests", "blobs", ".metadata", ".selections", "tokenizer", "draft", "target", "vision", "Caches"})
            if fixed == "huggingface" and path == root:
                dirs[:] = [d for d in dirs if d.startswith("models--")]
            files = set(filenames)
            if "model.json" in files and ("splash" in str(path).lower() or fixed == "splash") and "splash" in selected:
                cfg = metadata(path / "model.json")
                refs = cfg.get("files") or {}
                weights = [path / k for k in refs if Path(k).suffix in WEIGHTS] if isinstance(refs, dict) else []
                identity = tuple(sorted(str(p.resolve()) for p in weights))
                if identity and identity in assemblies:
                    dirs.clear()
                    continue
                assemblies.add(identity)
                size = weights_size(weights or [path / f for f in files if Path(f).suffix in WEIGHTS])
                name = str(cfg.get("model_id") or cfg.get("family") or path.name)
                alias = name
                if isinstance(cfg.get("model"), str) and Path(cfg["model"]).suffix == ".gguf":
                    name = Path(cfg["model"]).stem
                if port := remote.get(("splash", alias)):
                    ec = {"base_url": f"http://127.0.0.1:{port}", "remote_model": alias}
                else:
                    ec = {"managed": True, "prepared_model_path": str(path), "remote_model": alias}
                add("splash", name, path, size, "splash", "splash", ec=ec, allocation="coop_active" if port else "on_demand")
                dirs.clear()
                continue
            groups = defaultdict(list)
            for file in sorted(files):
                if ("mmproj" in file.lower() or "speed-projection" in file.lower() or file.lower().startswith(("mtp-", "projector", "ggml-vocab", "tokenizer", "vocab"))):
                    continue
                if file.lower().endswith(".strata") and "vision" not in file.lower():
                    groups[(file[:-7], 1, "strata")].append((1, path / file))
                if file.lower().endswith(".gguf"):
                    shard = SHARD.fullmatch(file)
                    source = fixed or ("strata" if "strata" in str(path).lower() or (path / file).resolve() in configs else "gguf")
                    if source not in {"gguf", "lmstudio", "strata"}:
                        continue
                    groups[(shard[1] if shard else file[:-5], int(shard[3]) if shard else 1, source)].append(
                        (int(shard[2]) if shard else 1, path / file))
            for (name, count, source), parts in groups.items():
                if len(parts) != count or sorted(i for i, _ in parts) != list(range(1, count + 1)):
                    continue
                first = min(parts)[1]
                ec = {}
                allocation = "on_demand"
                engine = "llama_cpp"
                if source == "strata":
                    engine = "strata"
                    if entry := configs.get(first.resolve()):
                        file, cfg = entry
                        name = cfg.get("model_name") or name
                        ec = {"config_file": str(file), "model_name": name}
                    if port := remote.get(("strata", name)):
                        ec.update(base_url=f"http://127.0.0.1:{port}", model_name=name)
                        allocation = "coop_active"
                if source == "lmstudio":
                    alias = "/".join(first.relative_to(root).parts[:-1]) or name
                    if alias in inventory["lmstudio"]["models"]:
                        engine, ec = "lmstudio", {"alias": alias}
                add(source, name, first, weights_size(f for _, f in parts), first.suffix[1:], engine,
                    ec=ec, allocation=allocation)
            if "config.json" not in files or fixed == "splash" or any(f.endswith(".strata") for f in files):
                continue
            cfg = metadata(path / "config.json")
            if any(marker in str(path).lower() for marker in ("speech_tokenizer", "dflash2", "/tokenizer/")):
                continue
            if not cfg.get("model_type") and not cfg.get("architectures"):
                continue
            if fixed == "huggingface" and (path.parent.name != "snapshots" or not path.parent.parent.name.startswith("models--")):
                continue
            weights = [path / f for f in files if f.endswith(".safetensors") and not f.startswith(("adapter_", "dflash"))]
            for index in (f for f in files if f.endswith(".safetensors.index.json")):
                mapping = metadata(path / index).get("weight_map")
                if not isinstance(mapping, dict) or not mapping or not all(isinstance(f, str) and f in files for f in mapping.values()):
                    weights = []
                    break
            for f in weights:
                m = re.fullmatch(r"(.+)-(\d{5})-of-(\d{5})\.safetensors", f.name)
                if m and (int(m[3]) > len(weights) or any(f"{m[1]}-{i:05}-of-{m[3]}.safetensors" not in files for i in range(1, int(m[3])+1))):
                    weights = []
                    break
            name = path.parent.parent.name[8:].replace("--", "/") if path.parent.name == "snapshots" else path.name
            quant = cfg.get("quantization") or cfg.get("quantization_config") or {}
            bits = quant.get("bits") if isinstance(quant, dict) else None
            add(fixed or "huggingface", name, path, weights_size(weights), "safetensors", "omlx", cfg,
                quant=f"{bits}bit" if bits else {"bfloat16": "bf16", "float16": "f16"}.get(cfg.get("torch_dtype", "")))
    for (source, name), port in remote.items():
        if source != "splash" or any(i["engine_config"].get("remote_model") == name for i in items.values()):
            continue
        size = int(remote_sizes[source, name] * GIB)
        add(source, name, home / ".splash" / f"port-{port}" / hashlib.sha256(name.encode()).hexdigest()[:12],
            size, "live", "splash", ec={"remote_model": name, "base_url": f"http://127.0.0.1:{port}"},
            allocation="coop_active")
    return {"sources": [s for s in SOURCES if s in selected], "candidates": sorted(items.values(), key=lambda i: (i["source"], i["name"], i["id"])),
            "inventory": inventory, "memory": memory.model_dump(), "warnings": warnings}

