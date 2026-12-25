import re
import subprocess

from tarmac.models import MemorySnapshot

GIB = 1024**3
KERNEL_PRESSURE = {1: "normal", 2: "warn", 4: "critical"}


def parse_kernel_pressure(output: str) -> int | None:
    try:
        level = int(output.strip())
    except ValueError:
        return None
    return level if level in KERNEL_PRESSURE else None


def parse_vm_stat(output: str) -> tuple[int, dict[str, int]]:
    page_size = re.search(r"page size of (\d+) bytes", output)
    if page_size is None:
        raise ValueError("vm_stat did not report a page size")
    counters = {
        name.strip('"'): int(count)
        for name, count in re.findall(r"^([^:\n]+):\s*(\d+)\.?\s*$", output, re.MULTILINE)
        if name != "Mach Virtual Memory Statistics"
    }
    return int(page_size[1]), counters


def parse_swap_usage(output: str) -> tuple[float, float]:
    values = {}
    unit_exponents = {"B": 0, "K": 1, "M": 2, "G": 3, "T": 4}
    for name, amount, unit in re.findall(
        r"\b(total|used)\s*=\s*(\d+(?:\.\d+)?)\s*([BKMGT])", output
    ):
        values[name] = float(amount) * 1024 ** unit_exponents[unit] / GIB
    if values.keys() != {"total", "used"}:
        raise ValueError("vm.swapusage did not report total and used swap")
    return values["used"], values["total"]


def _read(*command: str) -> str:
    return subprocess.check_output(command, text=True, timeout=5)


def probe_memory() -> MemorySnapshot:
    total = int(_read("/usr/sbin/sysctl", "-n", "hw.memsize")) / GIB
    page_size, pages = parse_vm_stat(_read("/usr/bin/vm_stat"))
    available = min(
        total,
        sum(pages[key] for key in (
            "Pages free", "Pages inactive", "Pages speculative", "Pages purgeable"
        )) * page_size / GIB,
    )
    wired = pages["Pages wired down"] * page_size / GIB
    swap_used, swap_total = parse_swap_usage(_read("/usr/sbin/sysctl", "vm.swapusage"))
    pressure = "normal"
    if available < 0.05 * total:
        pressure = "critical"
    elif available < 0.15 * total:
        pressure = "warn"
    try:
        kernel_level = parse_kernel_pressure(subprocess.check_output(
            ("/usr/sbin/sysctl", "-n", "kern.memorystatus_vm_pressure_level"),
            text=True, timeout=5, stderr=subprocess.DEVNULL,
        ))
    except (OSError, subprocess.SubprocessError):
        kernel_level = None
    return MemorySnapshot(
        total_gb=total, used_gb=total - available, available_gb=available,
        wired_gb=wired, swap_used_gb=swap_used, swap_total_gb=swap_total,
        pressure_level=KERNEL_PRESSURE.get(kernel_level, pressure),
        kernel_pressure_level=kernel_level,
    )
