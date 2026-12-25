"""Run the installed Splash updater with a restart limited to its registered job."""

import fcntl
import os
import re
import runpy
import subprocess
import sys
import time
from pathlib import Path
from tempfile import TemporaryDirectory


def _job() -> subprocess.CompletedProcess[str]:
    service = f"gui/{os.getuid()}/local.splash.qwen-uncensored"
    return subprocess.run(
        ["/bin/launchctl", "print", service], capture_output=True, text=True, check=True, timeout=10,
    )


def is_running() -> bool:
    return bool(re.search(r"^\s*pid = \d+", _job().stdout, re.MULTILINE))


def main() -> None:
    action, script, *args = sys.argv[1:]
    updater = runpy.run_path(script)["main"]
    runtime = updater.__globals__
    was_running = args.pop(0) == "running"

    def acceptance():
        if was_running:
            return runtime["local_api"]("/status", timeout=5)
        return {}

    def start():
        if not was_running:
            return
        service = f"gui/{os.getuid()}/local.splash.qwen-uncensored"
        subprocess.run(["/bin/launchctl", "kickstart", service], capture_output=True, check=True, timeout=15)
        deadline = time.monotonic() + 590
        while time.monotonic() < deadline:
            try:
                if acceptance().get("ready"):
                    return
            except (OSError, ValueError):
                # A newly started service can refuse connections until its model initializes.
                pass
            time.sleep(1)
        raise RuntimeError("The registered Splash service did not become ready.")

    # Reuse the updater's lock, archive verification, idle checks and rollback.
    # Its desktop startup helper can bootstrap jobs and change another engine's state.
    runtime.update(start=start, acceptance=acceptance, NET=runtime["LOCAL"])
    if action == "verify":
        if is_running() != was_running or (was_running and not acceptance().get("ready")):
            raise RuntimeError("The restored Splash service is not ready.")
        return
    state = runtime["STATE"]
    state.mkdir(parents=True, exist_ok=True)
    fd = os.open(state / "update.lock", os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, "r+") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        running = is_running()
        if action == "apply":
            if running != was_running:
                raise RuntimeError("Splash service state changed before maintenance.")
            # Keep Splash Local's desktop receipt separate from the Tarmac history.
            # The original script's receipt assumes its specific desktop chat test ran.
            with TemporaryDirectory(prefix="splash-receipt-") as scratch:
                runtime["STATE"] = Path(scratch)
                sys.argv = [script, "apply", *args]
                updater()
            return

        if action != "restore" or (running and not was_running):
            raise RuntimeError("Splash service state changed before rollback.")
        previous, expected = map(Path, args)
        current = runtime["CURRENT"]
        if not current.is_symlink() or current.resolve() != expected:
            raise RuntimeError("Splash link changed before rollback.")
        runtime["idle"]()
        runtime["stop"]()
        runtime["point"](previous)
        start()


if __name__ == "__main__":
    main()
