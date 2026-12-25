"""Explicit coordination with verified external listeners. No process-name kills."""

import asyncio
import os
import re
import subprocess
from urllib.parse import quote

import httpx

from tarmac.core.external import auth_headers
from tarmac.core.process_probe import listeners

# This is the installed job used by the Splash updater. Never accept labels from HTTP.
LAUNCH_LABELS = {"Splash": "local.splash.qwen-uncensored"}


def _stop_job(service):
    label = LAUNCH_LABELS[service.name]
    try:
        result = subprocess.run(["/bin/launchctl", "print", f"gui/{os.getuid()}/{label}"],
                                check=False, capture_output=True, text=True, timeout=3)
        if result.returncode or not re.search(rf"^\s*pid = {service.pid}\s*$", result.stdout, re.MULTILINE):
            return "ownership_changed"
        result = subprocess.run(["/bin/launchctl", "stop", label], check=False, capture_output=True, timeout=5)
        return "requested" if result.returncode == 0 else "failed"
    except (OSError, subprocess.TimeoutExpired):
        return "failed"


async def reclaim_services(services, keys, allow_stop):
    actions = []
    async with httpx.AsyncClient(trust_env=False, timeout=5) as client:
        for service in services:
            if not service.pid or service.residency in {"port_conflict", "idle", "auth_required"}:
                continue
            endpoints = {
                "Splash": [("/v1/memory/release", {})],
                "oMLX": [(f"/v1/models/{quote(model, safe='')}/unload", {}) for model in service.loaded_models],
                "ComfyUI": [("/free", {"unload_models": True, "free_memory": True})],
                "H3cApp": [("/api/cancel", {})] if service.residency == "loaded" else [],
            }.get(service.name, [])
            for path, payload in endpoints:
                action = {"service": service.name, "port": service.port, "pid": service.pid, "action": path}
                if (await asyncio.to_thread(listeners, [service.port])).get(service.port) != {service.pid}:
                    actions.append(action | {"status": "ownership_changed"})
                    break
                try:
                    response = await client.post(f"http://127.0.0.1:{service.port}{path}",
                                                 headers=auth_headers(keys.get(service.port)), json=payload)
                except httpx.RequestError:
                    actions.append(action | {"status": "unavailable"})
                    continue
                status = "requested" if response.is_success else "refused"
                if service.name == "Splash" and response.is_success:
                    try:
                        state = response.json()
                        weights = state.get("weights", {})
                        released = state.get("released") is True and weights.get("restoring") is False
                    except (ValueError, AttributeError):
                        released = False
                    if not released:
                        status = "unconfirmed"
                actions.append(action | {"status": status, "http_status": response.status_code})
                if allow_stop and service.name in LAUNCH_LABELS and response.status_code in {404, 405, 501}:
                    actions.append(action | {"action": f"launchctl stop {LAUNCH_LABELS[service.name]}",
                                             "status": await asyncio.to_thread(_stop_job, service)})
    return actions
