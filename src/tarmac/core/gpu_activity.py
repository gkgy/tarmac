"""A device-busy signal for background admission when clients bypass Tarmac."""

import plistlib
import subprocess
import sys


def gpu_busy() -> bool:
    if sys.platform != "darwin":
        return False
    try:
        raw = subprocess.check_output(
            ["/usr/sbin/ioreg", "-r", "-c", "AGXAccelerator", "-d", "1", "-a"], timeout=2,
        )
        return any(device.get("PerformanceStatistics", {}).get("Device Utilization %", 0) >= 20
                   for device in plistlib.loads(raw))
    except (OSError, subprocess.SubprocessError, plistlib.InvalidFileException):
        return False
