import re
import secrets
import shutil
from collections.abc import Iterable
from decimal import Decimal, InvalidOperation
from pathlib import Path

import httpx

from tarmac.adapters._chat import ChatAdapter, ChatServer, loopback_origin
from tarmac.adapters._local import reserve_managed_port
from tarmac.core.external import auth_headers
from tarmac.core.scheduler import AdapterOperationError
from tarmac.models import ModelSpec

INSTALLATION = Path("~/.local/lib/splash-current")

_KV_FORMATS = frozenset({"int8", "bf16", "nvfp4"})
_SIZE_UNITS = {
    unit + suffix: 1024**power
    for power, unit in enumerate(("K", "M", "G"), 1)
    for suffix in ("", "B", "IB")
}
_CONTEXT_UNITS = {"K": 1024, "M": 1_000_000}
_MIN_CACHE_HISTORY_SPACING = 4096
_MAX_CONTEXT_TOKENS = 1_048_576
_MAX_NUMBER_CHARS = 64
_SIZE_NUMBER = re.compile(r"\d+(?:\.\d+)?", re.ASCII)
_WHOLE_NUMBER = re.compile(r"\d+", re.ASCII)
_LONG_FLAG = re.compile(r"--[a-z0-9][a-z0-9-]*")
_UNSAFE_ARG_CHARS = re.compile(r"[;|&`]|\$\(")
_BOOLEAN_EXTRA_FLAGS = frozenset({
    "--allow-idle-sleep",
    "--announce-served-name",
    "--disable-ane",
    "--recalibrate-ane",
    "--strict-thinking",
})
_RESERVED_EXTRA_FLAGS = frozenset({
    "-h",
    "--help",
    "--api-key",
    "--binary",
    "--cache-dir",
    "--cache-history-spacing",
    "--host",
    "--max-cache-disk",
    "--model",
    "--model-dir",
    "--no-webui",
    "--offline",
    "--persistent-cache",
    "--port",
    "--serve-record",
})
_MAX_SIZE_BYTES = 2**63 - 1


def _parse_kv_format(model: ModelSpec, value: object) -> str:
    if not isinstance(value, str):
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.kv_format must be a string in {sorted(_KV_FORMATS)}"
        )
    normalized = value.strip().lower()
    if normalized not in _KV_FORMATS:
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.kv_format must be one of {', '.join(sorted(_KV_FORMATS))} (got {value!r})"
        )
    return normalized


def _parse_memory_size(
    model: ModelSpec, key: str, value: object, *, allow_off: bool, allow_zero: bool = False,
) -> str:
    if isinstance(value, bool):
        raise AdapterOperationError(f"{model.id}: splash engine_config.{key} cannot be a boolean")
    if isinstance(value, int):
        if allow_zero and value == 0:
            return "0"
        if not 1 <= value <= _MAX_SIZE_BYTES:
            raise AdapterOperationError(
                f"{model.id}: splash engine_config.{key} integer byte count must be between 1 and {_MAX_SIZE_BYTES}"
            )
        return str(value)
    if not isinstance(value, str):
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.{key} must be a Splash size string or positive integer"
        )
    stripped = value.strip()
    if not stripped:
        raise AdapterOperationError(f"{model.id}: splash engine_config.{key} cannot be empty")
    if allow_zero and stripped == "0":
        return "0"
    lower = stripped.lower()
    allowed_keywords = ("auto", "off") if allow_off else ("auto",)
    if lower in allowed_keywords:
        return lower
    upper = stripped.upper()
    multiplier = 1
    number_part = upper
    for suffix in sorted(_SIZE_UNITS, key=len, reverse=True):
        if upper.endswith(suffix):
            number_part, multiplier = upper[: -len(suffix)], _SIZE_UNITS[suffix]
            break
    if not _SIZE_NUMBER.fullmatch(number_part) or (multiplier == 1 and "." in number_part):
        expected = ("0", *allowed_keywords) if allow_zero else allowed_keywords
        raise AdapterOperationError(
            f"{model.id}: invalid splash engine_config.{key} {value!r}; "
            f"expected {', '.join(expected)} or a positive size such as 8G or 2048M"
        )
    if len(number_part) > _MAX_NUMBER_CHARS:
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.{key} {value!r} is out of valid byte range"
        )
    try:
        size = int(Decimal(number_part) * multiplier)
    except (ValueError, InvalidOperation, OverflowError):
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.{key} {value!r} is out of valid byte range"
        ) from None
    if not 1 <= size <= _MAX_SIZE_BYTES:
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.{key} {value!r} is out of valid byte range"
        )
    return stripped


def _parse_bool_option(model: ModelSpec, key: str, value: object) -> bool:
    if not isinstance(value, bool):
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.{key} must be a boolean (got {value!r})"
        )
    return value


def _parse_cache_history_spacing(model: ModelSpec, value: object) -> str:
    if isinstance(value, bool):
        raise AdapterOperationError(f"{model.id}: splash engine_config.cache_history_spacing cannot be a boolean")
    if isinstance(value, int):
        if not _MIN_CACHE_HISTORY_SPACING <= value <= _MAX_CONTEXT_TOKENS:
            raise AdapterOperationError(
                f"{model.id}: splash engine_config.cache_history_spacing must be between "
                f"{_MIN_CACHE_HISTORY_SPACING} and {_MAX_CONTEXT_TOKENS} tokens (got {value!r})"
            )
        return str(value)
    if not isinstance(value, str):
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.cache_history_spacing must be a token count string or positive integer"
        )
    stripped = value.strip()
    if not stripped:
        raise AdapterOperationError(f"{model.id}: splash engine_config.cache_history_spacing cannot be empty")
    upper = stripped.upper()
    number_part, multiplier = (upper[:-1], _CONTEXT_UNITS[upper[-1]]) if upper[-1] in _CONTEXT_UNITS else (upper, 1)
    if not _WHOLE_NUMBER.fullmatch(number_part):
        raise AdapterOperationError(
            f"{model.id}: invalid splash engine_config.cache_history_spacing {value!r}; "
            f"expected a token count from 4K to {_MAX_CONTEXT_TOKENS} such as 4K or 8K"
        )
    if len(number_part) > _MAX_NUMBER_CHARS:
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.cache_history_spacing {value!r} must be between "
            f"4K ({_MIN_CACHE_HISTORY_SPACING}) and {_MAX_CONTEXT_TOKENS} tokens"
        )
    try:
        tokens = int(number_part) * multiplier
    except ValueError:
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.cache_history_spacing {value!r} must be between "
            f"4K ({_MIN_CACHE_HISTORY_SPACING}) and {_MAX_CONTEXT_TOKENS} tokens"
        ) from None
    if not _MIN_CACHE_HISTORY_SPACING <= tokens <= _MAX_CONTEXT_TOKENS:
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.cache_history_spacing {value!r} must be between "
            f"4K ({_MIN_CACHE_HISTORY_SPACING}) and {_MAX_CONTEXT_TOKENS} tokens"
        )
    return upper


def _validate_cache_dir_components(model: ModelSpec, resolved: Path, root: Path, label: str) -> None:
    current = root
    for part in resolved.relative_to(root).parts:
        current = current / part
        if current.is_symlink():
            raise AdapterOperationError(
                f"{model.id}: splash {label} contains an unresolvable symlink (possible loop): {current}"
            )
        if current.exists() and not current.is_dir():
            raise AdapterOperationError(
                f"{model.id}: splash {label} points to or traverses a non-directory: {current}"
            )


def _validate_cache_dir(model: ModelSpec, value: object, external_root: Path) -> Path:
    if not isinstance(value, str):
        raise AdapterOperationError(f"{model.id}: splash engine_config.cache_dir must be a non-empty path string")
    if any(ord(ch) < 32 or ord(ch) == 127 for ch in value) or _UNSAFE_ARG_CHARS.search(value):
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.cache_dir contains disallowed characters"
        )
    stripped = value.strip()
    if not stripped:
        raise AdapterOperationError(f"{model.id}: splash engine_config.cache_dir cannot be empty")
    raw = Path(stripped)
    if ".." in raw.parts:
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.cache_dir cannot contain '..' path segments"
        )
    expanded = raw.expanduser()
    if not expanded.is_absolute():
        raise AdapterOperationError(f"{model.id}: splash engine_config.cache_dir must be an absolute path")
    try:
        root = external_root.resolve()
        resolved = expanded.resolve()
    except (OSError, RuntimeError) as exc:
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.cache_dir could not be resolved: {exc}"
        ) from None
    if resolved == root or not resolved.is_relative_to(root):
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.cache_dir must stay inside external storage root {root}: {resolved}"
        )
    _validate_cache_dir_components(model, resolved, root, "engine_config.cache_dir")
    return resolved


def _parse_ple_file_cache(model: ModelSpec, value: object) -> str:
    if isinstance(value, bool):
        return "on" if value else "off"
    if isinstance(value, str):
        normalized = value.strip().lower()
        if normalized in {"on", "off"}:
            return normalized
    raise AdapterOperationError(
        f"{model.id}: splash engine_config.ple_file_cache must be a boolean or 'on'/'off' (got {value!r})"
    )


def _match_flag_prefix(flag: str, candidates: Iterable[str]) -> str | None:
    if flag in candidates:
        return flag
    for known in sorted(candidates):
        if known.startswith(flag):
            return known
    return None


def _parse_extra_args(model: ModelSpec, value: object, emitted_flags: set[str]) -> list[str]:
    if not isinstance(value, list):
        raise AdapterOperationError(f"{model.id}: splash engine_config.extra_args must be a list of strings")
    parsed: list[str] = []
    pending_flag: str | None = None
    pending_index = -1
    for index, item in enumerate(value):
        if not isinstance(item, str):
            raise AdapterOperationError(
                f"{model.id}: splash engine_config.extra_args[{index}] must be a string"
            )
        if not item or not item.strip():
            raise AdapterOperationError(
                f"{model.id}: splash engine_config.extra_args[{index}] cannot be empty"
            )
        if any(ord(ch) < 32 or ord(ch) == 127 for ch in item) or _UNSAFE_ARG_CHARS.search(item):
            raise AdapterOperationError(
                f"{model.id}: splash engine_config.extra_args[{index}] contains disallowed characters"
            )
        if item in {"-", "--"}:
            raise AdapterOperationError(
                f"{model.id}: splash engine_config.extra_args[{index}] cannot be {item!r}"
            )
        if item.startswith("-"):
            if pending_flag is not None:
                raise AdapterOperationError(
                    f"{model.id}: splash engine_config.extra_args[{pending_index}] option {pending_flag} requires a value"
                )
            flag, sep, inline_value = item.partition("=")
            if not _LONG_FLAG.fullmatch(flag):
                raise AdapterOperationError(
                    f"{model.id}: splash engine_config.extra_args[{index}] must be a valid --option flag (got {item!r})"
                )
            if (reserved := _match_flag_prefix(flag, _RESERVED_EXTRA_FLAGS)) is not None:
                via = f" (via {flag})" if flag != reserved else ""
                raise AdapterOperationError(
                    f"{model.id}: splash engine_config.extra_args cannot override managed option {reserved}{via}"
                )
            if (conflict := _match_flag_prefix(flag, emitted_flags)) is not None:
                via = f" (via {flag})" if flag != conflict else ""
                raise AdapterOperationError(
                    f"{model.id}: splash engine_config.extra_args conflicts with configured option {conflict}{via}"
                )
            if (boolean_flag := _match_flag_prefix(flag, _BOOLEAN_EXTRA_FLAGS)) is not None:
                if sep:
                    raise AdapterOperationError(
                        f"{model.id}: splash engine_config.extra_args[{index}] boolean flag {boolean_flag} does not accept a value"
                    )
            elif sep:
                if not inline_value.strip():
                    raise AdapterOperationError(
                        f"{model.id}: splash engine_config.extra_args[{index}] has an empty value for {flag}"
                    )
            else:
                pending_flag = flag
                pending_index = index
            parsed.append(item)
        else:
            if pending_flag is None:
                raise AdapterOperationError(
                    f"{model.id}: splash engine_config.extra_args[{index}] has unexpected positional argument {item!r}"
                )
            pending_flag = None
            pending_index = -1
            parsed.append(item)
    if pending_flag is not None:
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.extra_args[{pending_index}] option {pending_flag} requires a value"
        )
    return parsed


def _build_option_args(
    model: ModelSpec, *, external_root: Path, outputs_root: Path,
) -> tuple[list[str], Path | None]:
    config = model.engine_config
    args: list[str] = []
    emitted_flags: set[str] = set()
    cache_dir_path: Path | None = None

    def add(flag: str, value: str) -> None:
        args.extend([flag, value])
        emitted_flags.add(flag)

    raw_max_cache_disk = config.get("max_cache_disk")
    max_cache_disk = (
        "0"
        if raw_max_cache_disk is None
        else _parse_memory_size(model, "max_cache_disk", raw_max_cache_disk, allow_off=False, allow_zero=True)
    )
    add("--max-cache-disk", max_cache_disk)

    raw_persistent_cache = config.get("persistent_cache")
    persistent_cache = (
        False
        if raw_persistent_cache is None
        else _parse_bool_option(model, "persistent_cache", raw_persistent_cache)
    )
    raw_cache_dir = config.get("cache_dir")
    if persistent_cache:
        if max_cache_disk == "0":
            raise AdapterOperationError(
                f"{model.id}: splash engine_config.persistent_cache requires a non-zero max_cache_disk "
                f"(got {raw_max_cache_disk!r})"
            )
        if raw_cache_dir is not None:
            cache_dir_path = _validate_cache_dir(model, raw_cache_dir, external_root)
        else:
            try:
                outputs = outputs_root.resolve()
                base = (outputs / "splash-prefix-cache").resolve()
                candidate = (base / model.id).resolve()
            except (OSError, RuntimeError) as exc:
                raise AdapterOperationError(
                    f"{model.id}: default splash prefix cache directory could not be resolved: {exc}"
                ) from None
            if candidate == base or not candidate.is_relative_to(base) or not candidate.is_relative_to(outputs):
                raise AdapterOperationError(
                    f"{model.id}: invalid default splash prefix cache directory: {candidate}"
                )
            _validate_cache_dir_components(model, candidate, outputs, "default prefix cache_dir")
            cache_dir_path = candidate
        args.append("--persistent-cache")
        emitted_flags.add("--persistent-cache")
        add("--cache-dir", str(cache_dir_path))
    elif raw_cache_dir is not None:
        raise AdapterOperationError(
            f"{model.id}: splash engine_config.cache_dir requires persistent_cache=True"
        )

    if (cache_history_spacing := config.get("cache_history_spacing")) is not None:
        spacing = _parse_cache_history_spacing(model, cache_history_spacing)
        if max_cache_disk == "0":
            raise AdapterOperationError(
                f"{model.id}: splash engine_config.cache_history_spacing requires a non-zero max_cache_disk"
            )
        add("--cache-history-spacing", spacing)

    if model.source == "splash" and model.idle_ttl_sec > 0:
        add("--idle-release", str(int(model.idle_ttl_sec)))
    if (context_size := config.get("context_size")) is not None:
        add("--max-context", str(context_size))
    if (max_memory_gb := config.get("max_memory_gb")) is not None:
        add("--max-memory", str(max_memory_gb * 1024**3))
    if (kv_format := config.get("kv_format")) is not None:
        add("--kv-format", _parse_kv_format(model, kv_format))
    if (ple_memory := config.get("ple_memory")) is not None:
        add("--ple-memory", _parse_memory_size(model, "ple_memory", ple_memory, allow_off=True))
    if (ple_file_cache := config.get("ple_file_cache")) is not None:
        add("--ple-file-cache", _parse_ple_file_cache(model, ple_file_cache))
    if (expert_memory := config.get("expert_memory")) is not None:
        add("--expert-memory", _parse_memory_size(model, "expert_memory", expert_memory, allow_off=True))
    if (sparse_kv_memory := config.get("sparse_kv_memory")) is not None:
        add("--sparse-kv-memory", _parse_memory_size(model, "sparse_kv_memory", sparse_kv_memory, allow_off=False))
    if (extra_args := config.get("extra_args")) is not None:
        args.extend(_parse_extra_args(model, extra_args, emitted_flags))
    return args, cache_dir_path


class SplashAdapter(ChatAdapter):
    name = "splash"
    ready_endpoint = "/v1/models"
    include_startup_log = False

    def __init__(self, storage_cfg):
        super().__init__(storage_cfg)
        self._session_key = secrets.token_urlsafe(32)

    def headers(self, model: ModelSpec, server: ChatServer) -> dict[str, str]:
        path = Path(model.engine_config.get("api_key_file", "~/.omlx/settings.json")).expanduser()
        headers = auth_headers(path)
        if not headers and model.engine_config.get("managed") and "api_key_file" not in model.engine_config:
            return {"Authorization": f"Bearer {self._session_key}"}
        if not headers and model.allocation == "coop_active" and "api_key_file" not in model.engine_config:
            return {}
        if not headers:
            raise AdapterOperationError(f"{model.id}: could not read a valid Splash API key from {path}")
        return headers

    async def _ready(self, model: ModelSpec, server: ChatServer) -> bool:
        if server.process is not None and server.process.returncode is not None:
            return False
        try:
            async with httpx.AsyncClient(trust_env=False, timeout=5) as client:
                response = await client.get(server.url + self.ready_endpoint, headers=self.headers(model, server))
                if response.status_code in {401, 403}:
                    raise AdapterOperationError(f"{model.id}: Splash rejected authentication (HTTP {response.status_code})")
                if not response.is_success:
                    return False
                models = response.json().get("data", [])
                if not any(item.get("id") == server.alias for item in models if isinstance(item, dict)):
                    raise AdapterOperationError(f"{model.id}: configured Splash model is absent at {server.url}")
                return True
        except httpx.RequestError:
            return False
        except (ValueError, AttributeError, TypeError):
            raise AdapterOperationError(f"{model.id}: invalid Splash model discovery response") from None

    async def start(self, model: ModelSpec) -> None:
        config = model.engine_config
        alias = config.get("remote_model", model.id)
        if not config.get("managed", False):
            server = ChatServer(loopback_origin(config.get("base_url", "http://127.0.0.1:8000"), model), alias)
            # An existing service should respond promptly and may belong to another workflow.
            if not await self._ready(model, server):
                raise AdapterOperationError(f"{model.id}: attached Splash is unavailable at {server.url}")
            self._servers[model.id] = server
            return

        installation = Path(config.get("installation", INSTALLATION)).expanduser().resolve()
        prepared = Path(config.get("prepared_model_path", model.path)).expanduser().resolve()
        if not (prepared / "model.json").is_file():
            raise AdapterOperationError(
                f"{model.id}: set prepared_model_path to a model assembly created by installed Splash: {prepared}"
            )
        option_args, cache_dir = _build_option_args(
            model,
            external_root=self.storage_cfg.external_root,
            outputs_root=self.storage_cfg.outputs_root,
        )
        with reserve_managed_port() as port:
            server = ChatServer(f"http://127.0.0.1:{port}", alias)
            key = self.headers(model, server)["Authorization"].removeprefix("Bearer ")
            home = self.output_directory("splash-state")
            if cache_dir is not None:
                if config.get("cache_dir") is None:
                    self.output_directory("splash-prefix-cache")
                cache_dir.mkdir(parents=True, exist_ok=True)
            args = [
                str(installation / "python/bin/python3"), "-m", "server.server",
                str(prepared), "--model", alias, "--host", "127.0.0.1", "--port", str(port),
                "--binary", str(installation / "engine/splash"), "--no-webui",
            ]
            if not (installation / "python/bin/python3").exists() and "installation" not in config:
                binary = shutil.which("splash")
                if not binary:
                    raise AdapterOperationError(f"{model.id}: install Splash to serve this model")
                args = [binary, "serve", "--model", alias, "--model-dir", str(prepared), "--offline",
                        "--host", "127.0.0.1", "--port", str(port), "--no-webui"]
                installation = prepared
            args.extend(option_args)
            await self.start_managed(
                model, server, args, cwd=installation,
                extra_env={"SPLASH_API_KEY": key, "PYTHONDONTWRITEBYTECODE": "1", "HOME": str(home)},
            )
