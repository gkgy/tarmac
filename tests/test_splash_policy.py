import fcntl

import pytest

from tarmac.core import splash_control as control
from tarmac.core import splash_policy as policy


@pytest.fixture
def local(tmp_path, monkeypatch):
    monkeypatch.setattr(policy, "STATE", tmp_path)
    monkeypatch.setattr(policy, "GATE", tmp_path / "inference.lock")
    monkeypatch.setattr(policy, "POLICY", tmp_path / "idle.json")


def test_offline_policy_persists_without_start(local, monkeypatch):
    monkeypatch.setattr(control, "_status", lambda _: {})
    control.apply(None, 7)
    assert control.describe(None)["state"] == "offline"
    assert policy.minutes() == 7


def test_active_stream_protects_policy(local):
    with policy.GATE.open("a") as stream:
        fcntl.flock(stream, fcntl.LOCK_SH)
        with pytest.raises(control.PolicyError, match="busy"):
            control.apply(None, 1)
    assert policy.minutes() == 10


def test_ready_listener_can_have_unloaded_weights(local, monkeypatch):
    monkeypatch.setattr(control, "_status", lambda _: {
        "ready": True, "weights": {"released": True, "restoring": False, "idle_release_seconds": 600},
    })
    assert control.describe(None)["state"] == "released"


def test_failed_change_restores_previous_timer(local, monkeypatch):
    monkeypatch.setattr(control, "_status", lambda _: {
        "ready": True, "tarmac_idle_policy": 1, "instance": {"pid": 12},
        "active_requests": [], "http": {"requests": {"active": 0}},
        "weights": {"restoring": False, "idle_release_seconds": 600},
    })
    monkeypatch.setattr(control, "_pid", lambda: 13)
    monkeypatch.setattr(control, "_restart", lambda: None)
    attempts = []

    def verify(key, minutes, previous):
        attempts.append((minutes, previous))
        if minutes == 1:
            raise control.PolicyError("startup")

    monkeypatch.setattr(control, "_wait", verify)
    with pytest.raises(control.PolicyError, match="rolled_back"):
        control.apply(None, 1)
    assert attempts == [(1, 12), (10, 13)]
    assert policy.minutes() == 10


def test_shared_gate_covers_post_and_status_remains_available(local):
    from types import SimpleNamespace

    observed = []

    class Handler:
        def do_POST(self):
            with pytest.raises(control.PolicyError, match="busy"):
                control.apply(None, 7)
            observed.append("served")

        def safe_error(self, error):
            observed.append(str(error))

    class Frontend:
        def status(self):
            return {"weights": {"released": True}}

    server = SimpleNamespace(FrontendHandler=Handler, FrontendServer=Frontend,
                             APIError=lambda status, *args: status, main=lambda: None)
    argv = []
    policy.serve(server, argv)
    assert argv == ["--idle-release", "10m"]
    Handler().do_POST()
    with policy.GATE.open("a") as maintenance:
        fcntl.flock(maintenance, fcntl.LOCK_EX)
        Handler().do_POST()
        assert Frontend().status()["tarmac_idle_policy"] == 1
    assert observed == ["served", "503"]
