import os
import plistlib
import re
from dataclasses import dataclass, field
from pathlib import Path

from tarmac.core.memory import GIB

SKIP = {".venv", "venv", "node_modules", ".git", "__pycache__"}
MODEL_FILES = {".gguf", ".safetensors", ".onnx", ".mlmodel", ".pte"}
ENGINE = re.compile(
    r"omlx|inkling|llama|strata|splash|whisper|magpie|ollama|lm.?studio|comfyui|h3metal|"
    r"h3capp|qwen|mlx|vllm|model[-_.](switch|night)|pi[-_.]local[-_.]switch|hermes",
    re.IGNORECASE,
)
PORT_OPTION = re.compile(r"^--(?:port|listen-port|server-port|http-port)(?:=(\d+))?$")
LOCAL_URL = re.compile(r"https?://(?:localhost|127\.0\.0\.1|0\.0\.0\.0|\[::1\]):(\d+)")


@dataclass
class Asset:
    path: Path
    external: bool
    estimated_bytes: int


@dataclass
class Service:
    label: str
    path: Path
    ports: list[int]


@dataclass
class Audit:
    assets: list[Asset] = field(default_factory=list)
    services: list[Service] = field(default_factory=list)
    duplicates: list[tuple[Asset, Asset]] = field(default_factory=list)
    skipped_roots: list[Path] = field(default_factory=list)
    truncated_roots: list[Path] = field(default_factory=list)


def _scan_root(root: Path, external: bool, depth: int, entry_limit: int, audit: Audit) -> None:
    remaining = entry_limit

    def walk(path: Path, level: int) -> int:
        nonlocal remaining
        size = 0
        model_files = False
        try:
            with os.scandir(path) as entries:
                for entry in entries:
                    if remaining == 0:
                        break
                    remaining -= 1
                    try:
                        if entry.name in SKIP or entry.is_symlink():
                            continue
                        if entry.is_file(follow_symlinks=False):
                            size += entry.stat(follow_symlinks=False).st_size
                            model_files |= Path(entry.name).suffix.lower() in MODEL_FILES
                        elif level < depth and entry.is_dir(follow_symlinks=False):
                            size += walk(path / entry.name, level + 1)
                    except OSError:
                        continue
        except OSError:
            return size
        if level == 1 or (level > 0 and (model_files or path.name.startswith("models--"))):
            audit.assets.append(Asset(path, external, size))
        return size

    walk(root, 0)
    if remaining == 0:
        audit.truncated_roots.append(root)


def scan_services(root: Path) -> list[Service]:
    services = []
    for path in sorted(root.glob("*.plist")):
        try:
            if path.is_symlink() or not path.is_file() or path.stat().st_size > 1024**2:
                continue
            with path.open("rb") as stream:
                plist = plistlib.load(stream)
            label = plist.get("Label", path.stem)
            args = [str(arg) for arg in plist.get("ProgramArguments", ())]
            if not ENGINE.search(" ".join([label, path.stem, str(plist.get("Program", "")), *args])):
                continue
            ports = {int(port) for arg in args for port in LOCAL_URL.findall(arg)}
            for index, arg in enumerate(args):
                option = PORT_OPTION.fullmatch(arg)
                if option:
                    value = option[1] or (args[index + 1] if index + 1 < len(args) else "")
                    if value.isascii() and value.isdecimal():
                        ports.add(int(value))
            for key, value in plist.get("EnvironmentVariables", {}).items():
                if (
                    (key.upper() == "PORT" or key.upper().endswith("_PORT"))
                    and str(value).isascii() and str(value).isdecimal()
                ):
                    ports.add(int(value))
            services.append(Service(label, path, sorted(port for port in ports if 1 <= port <= 65535)))
        except (OSError, ValueError, TypeError, AttributeError, OverflowError, plistlib.InvalidFileException):
            continue
    return services


def scan_assets(
    external_root: Path | None = None, home: Path | None = None,
    *, external_mounted: bool | None = None, depth: int = 5, entry_limit: int = 18_000,
) -> Audit:
    home = home if home is not None else Path.home()
    if external_root is None:
        from tarmac.config import load_tarmac_config
        external_root = load_tarmac_config().storage.external_root
    if external_mounted is None:
        external_mounted = os.path.ismount(external_root)
    audit = Audit()
    roots = (
        (external_root / "Models", True), (external_root / "AI", True),
        (home / "Models", False), (home / "AI", False),
        (home / ".lmstudio", False), (home / ".cache/huggingface", False),
    )
    for root, external in roots:
        if (external and not external_mounted) or not root.is_dir() or root.is_symlink():
            audit.skipped_roots.append(root)
            continue
        _scan_root(root, external, depth, entry_limit, audit)
    audit.assets.sort(key=lambda asset: (not asset.external, str(asset.path).casefold()))
    external_by_name: dict[str, list[Asset]] = {}
    for asset in audit.assets:
        if asset.external:
            external_by_name.setdefault(asset.path.name.casefold(), []).append(asset)
        elif asset.estimated_bytes:
            for match in external_by_name.get(asset.path.name.casefold(), ()):
                if match.estimated_bytes:
                    audit.duplicates.append((asset, match))
    audit.services = scan_services(home / "Library/LaunchAgents")
    return audit


def _cell(value: Path | str) -> str:
    return str(value).replace("|", "&#124;").replace("\n", " ")


def render_audit_markdown(audit: Audit) -> str:
    lines = [
        "# 本地 AI 资产盘点", "",
        "本次只读扫描统计了限定深度和条目数内的文件逻辑大小，跳过符号链接。目录之间的大小可能重叠。", "",
        f"- 资产目录：{len(audit.assets)}",
        f"- AI LaunchAgent 配置：{len(audit.services)}",
        f"- 内外盘同名目录组合：{len(audit.duplicates)}", "",
        "## 资产目录", "", "| 位置 | 目录 | 估算大小（GiB） |", "| --- | --- | ---: |",
    ]
    for asset in audit.assets:
        location = "外置 SSD" if asset.external else "用户目录"
        lines.append(f"| {location} | `{_cell(asset.path)}` | {asset.estimated_bytes / GIB:.2f} |")
    lines.extend([
        "", "## 内盘空间回收候选", "",
        "同名目录需要核对文件内容和服务引用后才能确认是否重复。", "",
        "| 用户目录 | 外置 SSD | 用户目录估算大小（GiB） |", "| --- | --- | ---: |",
    ])
    for internal, external in audit.duplicates:
        lines.append(f"| `{_cell(internal.path)}` | `{_cell(external.path)}` | {internal.estimated_bytes / GIB:.2f} |")
    if not audit.duplicates:
        lines.extend(["", "本次扫描未发现同名候选。"])
    lines.extend([
        "", "## AI LaunchAgent 配置", "",
        "端口来自配置中的显式声明。", "",
        "| 服务 | 配置文件 | 声明端口 |", "| --- | --- | --- |",
    ])
    for service in audit.services:
        ports = ", ".join(map(str, service.ports)) or "未识别"
        lines.append(f"| {_cell(service.label)} | `{_cell(service.path)}` | {ports} |")
    for title, paths in [("跳过的扫描根目录", audit.skipped_roots), ("达到条目上限的根目录", audit.truncated_roots)]:
        if paths:
            lines.extend(["", f"## {title}", ""])
            lines.extend(f"- `{_cell(path)}`" for path in paths)
    return "\n".join(lines) + "\n"
