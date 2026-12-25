"""Shared with the Splash Local launcher (standard library only)."""

import fcntl
import json
from pathlib import Path

STATE = Path.home() / "Library/Application Support/Splash Local"
POLICY = STATE / "tarmac-idle.json"
GATE = STATE / "tarmac-inference.lock"


def minutes():
    try:
        value = json.loads(POLICY.read_text())["minutes"]
    except FileNotFoundError:
        return 10
    if type(value) is not int or not 1 <= value <= 1440:
        raise ValueError("Invalid Splash idle duration")
    return value


def serve(server, argv):
    # Hold a shared lock through upload, generation, and the final streamed response.
    # A policy change takes the exclusive lock before it restarts this one service.
    post = server.FrontendHandler.do_POST
    status = server.FrontendServer.status

    def guarded_post(handler):
        with GATE.open("a") as gate:
            try:
                fcntl.flock(gate, fcntl.LOCK_SH | fcntl.LOCK_NB)
            except BlockingIOError:
                handler.safe_error(server.APIError(503, "Splash is applying its idle policy", "engine_busy"))
                return
            return post(handler)

    def managed_status(frontend):
        return dict(status(frontend), tarmac_idle_policy=1)

    server.FrontendHandler.do_POST = guarded_post
    server.FrontendServer.status = managed_status
    argv.extend(["--idle-release", f"{minutes()}m"])
    server.main()
