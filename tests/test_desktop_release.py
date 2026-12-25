from pathlib import Path

from tarmac.core import external, incidents, launcher
from tarmac.models import ExternalServiceStatus


def test_only_verified_normal_services_are_cooperative():
    for port, name in [(3425, "magpie"), (18084, "Strata"), (8000, "Splash")]:
        service = ExternalServiceStatus(name, port, listening=True, pid=42, process_name=name)
        assert external.service_category(service, set()) == "cooperative"
        service.residency = "port_conflict"
        assert external.service_category(service, {(name, port)}) == "conflict"
    unknown = ExternalServiceStatus("custom", 23456, listening=True)
    assert external.service_category(unknown, set()) == "unmanaged"
    unknown.pid = 42
    assert external.service_category(unknown, {("custom", 23456)}) == "cooperative"


def test_incident_bursts_keep_detail_and_split_after_sixty_seconds():
    rows = [{"id": i, "model": "m", "phase": "admission", "reason": r, "occurred": f"2026-12-05T00:{t}+00:00"}
            for i, t, r in [(4, "02:10", "A"), (3, "00:59", "A"), (2, "00:51", "B"), (1, "00:00", "A")]]
    bursts = incidents.incident_bursts(rows)
    assert [[r["id"] for r in burst] for burst in bursts] == [[4], [3, 1], [2]]


def test_default_system_application_path():
    assert launcher._install_paths(None)[0] == Path("/Applications/Tarmac.app")
