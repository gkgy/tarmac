"""Local listener identities and physical memory attribution from a single OS snapshot."""

import ctypes
import os
import re
import subprocess
import sys
from collections import defaultdict
from dataclasses import dataclass, field
from functools import cache
from pathlib import Path

from tarmac.core.memory import GIB
from tarmac.models import ProcessStatus


@dataclass(frozen=True)
class Process:
    pid: int
    parent: int
    group: int
    command: str = field(repr=False)

    @property
    def entrypoint(self) -> str:
        # Only inspect the executable / interpreter entrypoint. Arbitrary arguments
        # (prompts, model paths and API keys) are neither signatures nor public data.
        words = self.command.split()
        if not words:
            return ""
        binary = Path(words[0]).name.lower()
        if re.fullmatch(r"python(?:w|[\d.]*)?|node|bun", binary):
            for i, arg in enumerate(words[1:], 1):
                if arg == "-m" and i + 1 < len(words):
                    return words[i + 1]
                if arg in {"-c", "-e"}:
                    break
                if arg in {"-u", "-B", "-O", "-I"}:
                    continue
                if not arg.startswith("-"):
                    return arg
                break
        return words[0]

    @property
    def engine(self) -> str | None:
        entry = self.entrypoint.lower()
        name = Path(entry).name
        if name == "splash" and "serve-native" in self.command.split():
            return "Splash"
        if entry.endswith("/splash-qwen/server-entry.py") or (
            entry == "server.server" and re.search(r"/splash-(?:current|[\d.]+)/python/", self.command.split()[0])
        ):
            return "Splash"
        if entry.endswith("/polystrata/serve/server.py"):
            return "PolyStrata"
        if name == "strata" or entry.endswith("/strata.app/contents/resources/control/serve/server.py"):
            return "Strata"
        if entry.endswith("/comfyui/main.py"):
            return "ComfyUI"
        if re.search(r"/pi-local-switch/[^/]+\.py$", entry):
            return "pi-local-switch"
        if entry.endswith("/laya-jev/server.py") or name in {"laya-mlx", "laya_mlx"} or name.startswith("laya_mlx."):
            return "Laya-MLX"
        for module in ("mlx_lm", "mlx_vlm", "omlx"):
            if name == module or name.startswith(module + "."):
                return "oMLX" if module == "omlx" else module
        return {"omlx-server": "oMLX", "h3capp": "H3cApp", "llama-server": "llama-server", "h3metal": "h3metal",
                "magpie": "magpie"}.get(name)

    def describe(self, footprint: float | None) -> ProcessStatus:
        binary = Path(self.command.split()[0]).name
        entry = Path(self.entrypoint).name
        return ProcessStatus(self.engine or "unrecognized", self.pid, binary,
                             binary if entry == binary else f"{binary} {entry}", footprint)


def _output(args: list[str], timeout=2) -> str:
    try:
        result = subprocess.run(args, check=False, capture_output=True, text=True, errors="replace", timeout=timeout)
    except (OSError, subprocess.TimeoutExpired):
        return ""
    return result.stdout if result.returncode in {0, 1} else ""


def declared_engine_ports():
    result = {}
    rows = _output(["/bin/ps", "-ww", "-axo", "pid=,ppid=,pgid=,command="])
    for row in rows.splitlines():
        fields = row.split(None, 3)
        if len(fields) != 4 or not all(v.isdigit() for v in fields[:3]):
            continue
        process = Process(*map(int, fields[:3]), fields[3])
        if process.engine in {"Splash", "Strata"}:
            match = re.search(r"(?:^|\s)--port(?:=|\s+)([0-9]{1,5})(?:\s|$)", process.command)
            if match and 0 < int(match[1]) <= 65535:
                result[int(match[1])] = process.engine
    return result


def listeners(ports) -> dict[int, set[int]]:
    if not ports:
        return {}
    output = _output(["/usr/sbin/lsof", "-nP", "-a", "-iTCP:" + ",".join(map(str, sorted(ports))),
                      "-sTCP:LISTEN", "-Fpcn"])
    found = defaultdict(set)
    pid = None
    for line in output.splitlines():
        if line.startswith("p") and line[1:].isdigit():
            pid = int(line[1:])
        elif pid and (endpoint := re.fullmatch(r"n(?:127\.0\.0\.1|\*):([0-9]+)", line)):
            found[int(endpoint[1])].add(pid)
    return dict(found)


@cache
def _rusage():
    if sys.platform != "darwin":
        return None
    try:
        call = ctypes.CDLL("/usr/lib/libproc.dylib").proc_pid_rusage
    except (OSError, AttributeError):
        return None
    call.argtypes = (ctypes.c_int, ctypes.c_int, ctypes.c_void_p)
    call.restype = ctypes.c_int
    return call


def footprint_bytes(pid: int) -> int | None:
    # Darwin sys/resource.h: v4 starts with ri_uuid[16] followed by 35 uint64s.
    # ri_phys_footprint is the eighth uint64. The kernel writes the entire v4.
    buffer = (ctypes.c_uint64 * 37)()
    call = _rusage()
    if call is not None and call(pid, 4, ctypes.byref(buffer)) == 0:
        return buffer[9]
    return None


def _pid_exists(pid: int) -> bool:
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True  # EPERM still confirms that the PID exists.
    return True


def _top_footprints(pids: list[int]) -> dict[int, int]:
    args = ["/usr/bin/top", "-l", "1", "-stats", "pid,mem"]
    for pid in pids:
        args.extend(["-pid", str(pid)])
    output = _output(args, timeout=3)
    sizes = {}
    for pid, value, unit in re.findall(r"^\s*(\d+)\s+(\d+(?:\.\d+)?)([BKMGTP]?)\+?\s*$", output, re.MULTILINE):
        sizes[int(pid)] = int(float(value) * 1024 ** ("BKMGTP".index(unit or "B")))
    return sizes


@dataclass
class ProcessSnapshot:
    owners: dict[int, ProcessStatus]
    unmanaged: list[ProcessStatus]
    ambiguous: set[int] = field(default_factory=set)
    managed_ports: set[int] = field(default_factory=set)


def process_snapshot(ports, managed_groups=()) -> ProcessSnapshot:
    by_port = listeners(ports)
    rows = _output(["/bin/ps", "-ww", "-axo", "pid=,ppid=,pgid=,command="])
    processes = {}
    for line in rows.splitlines():
        fields = line.split(None, 3)
        if len(fields) != 4 or not all(v.isdigit() for v in fields[:3]):
            continue
        if fields[3] == "/bin/ps -ww -axo pid=,ppid=,pgid=,command=":
            continue  # The observer exits before footprint collection.
        process = Process(*map(int, fields[:3]), fields[3])
        processes[process.pid] = process
    children = defaultdict(list)
    for proc in processes.values():
        children[proc.parent].append(proc.pid)

    owned = {p.pid for p in processes.values() if p.group in managed_groups}
    listener_roots = {pid for pids in by_port.values() for pid in pids}
    used = set(owned)
    sizes = {}

    def tree(root):
        found, pending = set(), [root]
        while pending:
            pid = pending.pop()
            if pid in used or pid not in processes:
                continue
            used.add(pid)
            found.add(pid)
            pending.extend(child for child in children[pid] if child not in listener_roots)
        return found

    trees = {pid: tree(pid) for pid in sorted(listener_roots)}
    heavy = {"h3metal", "llama-server", "mlx_lm", "mlx_vlm", "ComfyUI", "Strata", "Splash"}
    candidates = {p.pid for p in processes.values() if p.pid not in used and p.engine in heavy}
    roots = []
    for pid in sorted(candidates):
        ancestor = processes[pid].parent
        while ancestor in processes and ancestor > 1 and ancestor not in candidates:
            ancestor = processes[ancestor].parent
        if ancestor not in candidates and pid not in used:
            roots.append(pid)
            trees[pid] = tree(pid)

    for members in trees.values():
        for pid in members:
            sizes[pid] = footprint_bytes(pid)
    if sys.platform == "darwin":
        missing = [pid for pid, value in sizes.items()
                   if value is None and (_rusage() is None or _pid_exists(pid))]
        if missing:
            sizes.update(_top_footprints(missing))

    def describe(pid):
        values = [sizes[p] for p in trees[pid]]
        total = sum(values) / GIB if values and None not in values else None
        return processes[pid].describe(total)

    owners = {}
    attributed = set()
    ambiguous = set()
    managed_ports = set()
    for port, pids in by_port.items():
        if pids & owned:
            managed_ports.add(port)
            continue
        if len(pids) != 1:
            ambiguous.add(port)
            continue
        pid = next(iter(pids))
        if pid in processes:
            info = describe(pid)
            if pid in attributed:
                info.footprint_gb = None
            attributed.add(pid)
            owners[port] = info
    return ProcessSnapshot(owners, [describe(pid) for pid in roots], ambiguous, managed_ports)
