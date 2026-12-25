from collections import namedtuple
from pathlib import Path

import pytest

from tarmac.core import memory, volume

VM_STAT = """Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:  65536.
Pages inactive: 65536.
Pages speculative: 65536.
Pages purgeable: 65536.
Pages wired down: 131072.
"Translation faults": 711.
"""


def test_memory_parser_and_snapshot(monkeypatch):
    page_size, counts = memory.parse_vm_stat(VM_STAT)
    assert page_size == 16384
    assert counts["Translation faults"] == 711
    assert memory.parse_swap_usage("vm.swapusage: total = 4.0G used = 1536.00M") == (1.5, 4.0)

    def read(*command):
        return {
            "hw.memsize": str(64 * memory.GIB),
            "/usr/bin/vm_stat": VM_STAT,
            "vm.swapusage": "total = 4.0G used = 1536.00M",
        }[command[-1]]

    monkeypatch.setattr(memory, "_read", read)
    def no_sysctl(*args, **kwargs):
        raise OSError("kernel probe unavailable")

    monkeypatch.setattr(memory.subprocess, "check_output", no_sysctl)
    snapshot = memory.probe_memory()
    assert (snapshot.total_gb, snapshot.used_gb, snapshot.available_gb, snapshot.wired_gb) == (64, 60, 4, 2)
    assert (snapshot.swap_used_gb, snapshot.swap_total_gb, snapshot.pressure_level) == (1.5, 4, "warn")
    assert snapshot.kernel_pressure_level is None
    monkeypatch.setattr(memory.subprocess, "check_output", lambda *args, **kwargs: "1\n")
    snapshot = memory.probe_memory()
    assert (snapshot.pressure_level, snapshot.kernel_pressure_level) == ("normal", 1)


@pytest.mark.parametrize("value, result", [(" 2\n", 2), ("4", 4), ("8", None), ("invalid", None)])
def test_kernel_pressure_parser(value, result):
    assert memory.parse_kernel_pressure(value) == result


@pytest.mark.parametrize("parser", [memory.parse_vm_stat, memory.parse_swap_usage])
def test_reject_malformed_probe(parser):
    with pytest.raises(ValueError):
        parser("invalid")


def test_volume_rejects_local_folders_and_symlinks(config, tmp_path, monkeypatch):
    storage = config.storage
    storage.external_root = tmp_path
    assert not volume.VolumeGuard(storage).status().mounted
    alias = tmp_path / "alias"
    alias.symlink_to(tmp_path, target_is_directory=True)
    storage.external_root = alias
    monkeypatch.setattr(volume.os.path, "ismount", lambda _: True)
    assert not volume.VolumeGuard(storage).status().mounted
    with pytest.raises(volume.VolumeUnavailableError):
        volume.build_subprocess_env(storage)
    storage.external_root = Path("/")
    assert not volume.VolumeGuard(storage).status().mounted


def test_mounted_volume_health_and_subprocess_environment(config, tmp_path, monkeypatch):
    storage = config.storage
    storage.external_root = tmp_path
    storage.models_root = tmp_path / "models"
    storage.caches_root = tmp_path / "caches"
    storage.outputs_root = tmp_path / "outputs"
    monkeypatch.setattr(volume.os.path, "ismount", lambda path: path == tmp_path)
    usage = namedtuple("Usage", "total used free")
    monkeypatch.setattr(volume.shutil, "disk_usage", lambda _: usage(100 * memory.GIB, 75 * memory.GIB, 25 * memory.GIB))
    status = volume.VolumeGuard(storage).status()
    assert status.mounted and status.healthy and status.free_gb == 25
    env = volume.build_subprocess_env(storage)
    assert env["HF_HOME"] == str(tmp_path / "caches/huggingface")
    assert env["UV_CACHE_DIR"] == str(tmp_path / "caches/uv")
    assert env["TARMAC_MODELS_ROOT"] == str(storage.models_root)
    assert env["LEGION_MODELS_ROOT"] == env["TARMAC_MODELS_ROOT"]
    assert env["LEGION_OUTPUTS_ROOT"] == env["TARMAC_OUTPUTS_ROOT"] == str(storage.outputs_root)
    storage.models_root = tmp_path.parent / "elsewhere"
    with pytest.raises(volume.VolumeUnavailableError):
        volume.build_subprocess_env(storage)
    storage.min_free_gb = 26
    assert not volume.VolumeGuard(storage).status().healthy
