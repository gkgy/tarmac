import os
import shutil
import stat
from pathlib import Path

from tarmac.adapters._chat import ChatAdapter, ChatServer
from tarmac.adapters._local import reserve_managed_port
from tarmac.core.scheduler import AdapterOperationError
from tarmac.models import ModelSpec

_SHELL_INJECTION_CHARS = frozenset(";&|`$()<>\"'\\\n\r\t\x00")
_RESERVED_FLAGS = frozenset({"--host", "--port", "-m", "--model", "-a", "--alias"})
_STRUCTURED_FLAG_GROUPS = {
    "-c": "ctx",
    "--ctx-size": "ctx",
    "-ngl": "ngl",
    "--n-gpu-layers": "ngl",
    "-np": "parallel",
    "--parallel": "parallel",
    "-md": "draft",
    "--model-draft": "draft",
    "--spec-draft-model": "draft",
}
_SINGLETON_FLAG_GROUPS = {
    "--fit": "fit",
    "-fit": "fit",
    "--spec-type": "spec_type",
}


def default_executable(home: Path) -> Path:
    lib = home / ".local/lib"
    current = lib / "llama-current/llama-server"
    return current if current.is_file() else Path(shutil.which("llama-server") or lib / "llama-b12631/llama-server")


def validate_server_bin(raw: object, model_id: str) -> Path:
    if not isinstance(raw, (str, Path)):
        raise AdapterOperationError(f"{model_id}: server_bin must be a path string")
    text = str(raw)
    if (
        not text
        or text != text.strip()
        or text.startswith("-")
        or any(ord(ch) < 32 or ord(ch) == 127 or ch.isspace() or ch in _SHELL_INJECTION_CHARS for ch in text)
    ):
        raise AdapterOperationError(f"{model_id}: invalid server_bin path {text!r}")
    raw_path = Path(text)
    if ".." in raw_path.parts:
        raise AdapterOperationError(f"{model_id}: server_bin must not contain '..': {text!r}")
    path = raw_path.expanduser()
    if not path.is_absolute() or ".." in path.parts:
        raise AdapterOperationError(f"{model_id}: server_bin must be an absolute path: {text!r}")
    try:
        path.lstat()
        resolved = path.resolve(strict=True)
        st = resolved.stat()
    except (OSError, RuntimeError) as exc:
        raise AdapterOperationError(f"{model_id}: server_bin does not resolve to an existing file: {path}") from exc
    if not stat.S_ISREG(st.st_mode):
        raise AdapterOperationError(f"{model_id}: server_bin must be a regular file: {resolved}")
    if not os.access(resolved, os.X_OK):
        raise AdapterOperationError(f"{model_id}: server_bin is not executable: {resolved}")
    return resolved


def _gguf(model: ModelSpec, key: str, *, projector: bool = False, optional: bool = False) -> Path | None:
    configured = model.engine_config.get(key)
    root = model.path.parent if model.path.is_file() else model.path
    resolved_root = root.resolve(strict=False)
    if configured is not None:
        if not isinstance(configured, (str, Path)) or not str(configured).strip():
            raise AdapterOperationError(f"{model.id}: {key} must be a relative GGUF path under {root}")
        rel = Path(configured)
        if rel.is_absolute() or str(configured).startswith("~") or ".." in rel.parts:
            raise AdapterOperationError(f"{model.id}: {key} must stay within {root}")
        candidate = root / rel
        try:
            candidate.lstat()
            resolved_candidate = candidate.resolve(strict=True)
            st = resolved_candidate.stat()
        except (OSError, RuntimeError) as exc:
            raise AdapterOperationError(f"{model.id}: set {key} to one existing GGUF file under {root}") from exc
        if not resolved_candidate.is_relative_to(resolved_root):
            raise AdapterOperationError(f"{model.id}: {key} escapes model directory {root}")
        if not stat.S_ISREG(st.st_mode) or resolved_candidate.suffix.lower() != ".gguf":
            raise AdapterOperationError(f"{model.id}: set {key} to one existing GGUF file under {root}")
        return candidate
    if optional:
        return None
    if model.path.is_file() and not projector:
        files = [model.path]
    else:
        files = sorted(
            entry for entry in root.glob("*.gguf")
            if entry.name.lower().startswith("mmproj") == projector and entry.is_file()
        )
    if projector and not files:
        return None
    if len(files) != 1 or not files[0].is_file() or files[0].suffix.lower() != ".gguf":
        raise AdapterOperationError(f"{model.id}: set {key} to one existing GGUF file under {root}")
    return files[0]


def _prepare_extra_args(model_id: str, raw: object, *, has_draft_file: bool) -> tuple[list[str], set[str]]:
    if raw is None:
        return [], set()
    if not isinstance(raw, (list, tuple)):
        raise AdapterOperationError(f"{model_id}: extra_args must be a list of strings")
    args: list[str] = []
    seen_groups: set[str] = set()
    seen_singletons: set[str] = set()
    for item in raw:
        if not isinstance(item, str) or not item or "\x00" in item:
            raise AdapterOperationError(f"{model_id}: extra_args entries must be non-empty strings")
        args.append(item)
        flag = item.split("=", 1)[0] if item.startswith("-") else ""
        if flag in _RESERVED_FLAGS:
            raise AdapterOperationError(f"{model_id}: extra_args cannot override managed flag {flag}")
        if flag in _STRUCTURED_FLAG_GROUPS:
            group = _STRUCTURED_FLAG_GROUPS[flag]
            if group in seen_groups:
                raise AdapterOperationError(f"{model_id}: duplicate {flag} in extra_args")
            seen_groups.add(group)
        if flag in _SINGLETON_FLAG_GROUPS:
            singleton = _SINGLETON_FLAG_GROUPS[flag]
            if singleton in seen_singletons:
                raise AdapterOperationError(f"{model_id}: conflicting duplicate {flag} in extra_args")
            seen_singletons.add(singleton)
    if has_draft_file and "draft" in seen_groups:
        raise AdapterOperationError(f"{model_id}: specify draft_model_file or -md/--model-draft/--spec-draft-model, not both")
    return args, seen_groups


class LlamaCppAdapter(ChatAdapter):
    name = "llama_cpp"

    async def start(self, model: ModelSpec) -> None:
        gguf = _gguf(model, "model_file")
        projector = _gguf(model, "mmproj_file", projector=True)
        draft = _gguf(model, "draft_model_file", optional=True)
        cfg = model.engine_config
        if "server_bin" in cfg and cfg["server_bin"] is not None:
            binary = str(validate_server_bin(cfg["server_bin"], model.id))
        else:
            binary = str(Path(cfg.get("executable", default_executable(Path.home()))).expanduser())
        extra_args, seen_groups = _prepare_extra_args(
            model.id, cfg.get("extra_args"), has_draft_file=draft is not None,
        )
        with reserve_managed_port() as port:
            args = [
                binary, "--host", "127.0.0.1", "--port", str(port),
                "--model", str(gguf), "--alias", model.id,
            ]
            if "ctx" not in seen_groups:
                args.extend(("--ctx-size", str(cfg.get("context_size", 4096))))
            if "parallel" not in seen_groups:
                args.extend(("--parallel", "1"))
            if "ngl" not in seen_groups:
                args.extend(("--n-gpu-layers", str(cfg.get("gpu_layers", 99))))
            if projector:
                args.extend(("--mmproj", str(projector)))
            if draft:
                args.extend(("-md", str(draft)))
            args.extend(extra_args)
            await self.start_managed(model, ChatServer(f"http://127.0.0.1:{port}", model.id), args)
