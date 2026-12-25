"""Configure the native idle timer on the registered Splash Local service."""

import fcntl
import json
import os
import re
import subprocess
import time

import httpx

from tarmac.core import splash_policy as policy
from tarmac.core.external import auth_headers
from tarmac.core.process_probe import listeners

JOB = f"gui/{os.getuid()}/local.splash.qwen-uncensored"


class PolicyError(RuntimeError):
    pass


def _pid():
    job = subprocess.run(["/bin/launchctl", "print", JOB], check=False, capture_output=True, text=True, timeout=5)
    match = re.search(r"^\s*pid = (\d+)\s*$", job.stdout, re.MULTILINE)
    return int(match[1]) if match else None


def _status(key_file):
    pid = _pid()
    owners = listeners([8000]).get(8000, set())
    if not owners and not pid:
        return {}
    if not pid or owners != {pid}:
        raise PolicyError("listener")
    with httpx.Client(trust_env=False, timeout=3) as client:
        response = client.get("http://127.0.0.1:8000/status", headers=auth_headers(key_file))
        response.raise_for_status()
        data = response.json()
    if data.get("instance", {}).get("pid") != pid or data.get("transport", {}).get("status_stale"):
        raise PolicyError("unavailable")
    return data


def describe(key_file):
    saved = policy.minutes()
    try:
        data = _status(key_file)
    except (OSError, httpx.HTTPError, ValueError, PolicyError, subprocess.SubprocessError):
        return {"state": "unknown", "minutes": saved}
    weights = data.get("weights", {})
    state = "unknown"
    if not data:
        state = "offline"
    elif weights.get("restoring"):
        state = "restoring"
    elif type(weights.get("released")) is bool and data.get("ready"):
        state = "released" if weights["released"] else "loaded"
    return {"state": state, "minutes": saved, "effective_seconds": weights.get("idle_release_seconds"),
            "model": data.get("instance", {}).get("model"), "restores": weights.get("restores"),
            "connected": data.get("tarmac_idle_policy") == 1}


def _save(value):
    tmp = policy.POLICY.with_suffix(".tmp")
    tmp.write_text(json.dumps({"minutes": value}) + "\n")
    tmp.replace(policy.POLICY)


def _restart():
    subprocess.run(["/bin/launchctl", "kickstart", "-k", JOB], check=True, capture_output=True, timeout=45)


def _wait(key_file, value, previous_pid):
    deadline = time.monotonic() + 150
    while time.monotonic() < deadline:
        try:
            data = _status(key_file)
            if (data.get("ready") and data.get("instance", {}).get("pid") != previous_pid
                    and data.get("tarmac_idle_policy") == 1
                    and data.get("weights", {}).get("idle_release_seconds") == value * 60):
                return
        except (httpx.HTTPError, PolicyError, OSError, ValueError):
            pass
        time.sleep(1)
    raise PolicyError("startup")


def apply(key_file, value):
    policy.STATE.mkdir(parents=True, exist_ok=True)
    with (policy.STATE / "update.lock").open("a") as update, policy.GATE.open("a") as gate:
        try:
            for lock in (update, gate):
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as error:
            raise PolicyError("busy") from error
        data = _status(key_file)
        old = policy.minutes()
        if data:
            if not data.get("ready") or data.get("tarmac_idle_policy") != 1:
                raise PolicyError("unavailable")
            if data.get("weights", {}).get("idle_release_seconds") == value * 60:
                _save(value)
                return
            if (data.get("active_requests") != [] or data.get("http", {}).get("requests", {}).get("active") != 0
                    or data.get("weights", {}).get("restoring") is not False):
                raise PolicyError("busy")
        _save(value)
        if not data:
            return
        try:
            _restart()
            _wait(key_file, value, data["instance"]["pid"])
        except Exception as error:
            _save(old)
            previous_pid = _pid()
            _restart()
            _wait(key_file, old, previous_pid)
            raise PolicyError("rolled_back") from error
