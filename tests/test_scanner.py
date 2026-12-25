import plistlib

from tarmac.registry.scanner import render_audit_markdown, scan_assets


def test_scan_finds_duplicates_and_ports_without_following_symlinks(tmp_path):
    external = tmp_path / "external"
    home = tmp_path / "home"
    for root in (external, home):
        model = root / "Models/Example"
        model.mkdir(parents=True)
        (model / "model.gguf").write_bytes(b"model")
        (model / ".venv").mkdir()
        (model / ".venv/skip.gguf").write_bytes(b"skipped")
        (model / "linked.gguf").symlink_to(model / "model.gguf")
    agents = home / "Library/LaunchAgents"
    agents.mkdir(parents=True)
    (agents / "local.omlx.plist").write_bytes(plistlib.dumps({
        "Label": "local.omlx", "ProgramArguments": ["omlx", "--port", "12345", "--port=12346", "secret-token"],
    }))
    (agents / "unrelated.plist").write_bytes(plistlib.dumps({"Label": "unrelated"}))
    (agents / "broken.plist").write_text("broken")
    audit = scan_assets(external, home, external_mounted=True)
    assert len(audit.duplicates) == 1
    internal, external_asset = audit.duplicates[0]
    assert internal.path == home / "Models/Example"
    assert external_asset.estimated_bytes == internal.estimated_bytes == 5
    assert [service.ports for service in audit.services] == [[12345, 12346]]
    report = render_audit_markdown(audit)
    assert "本地 AI 资产盘点" in report
    assert "内盘空间回收候选" in report
    assert "local.omlx" in report
    assert "secret-token" not in report
    assert not scan_assets(external, home, external_mounted=False).duplicates


def test_scan_entry_budget(tmp_path):
    (tmp_path / "Models/Example").mkdir(parents=True)
    for index in range(10):
        (tmp_path / f"Models/Example/{index}.gguf").touch()
    audit = scan_assets(tmp_path / "absent", tmp_path, entry_limit=3)
    assert audit.truncated_roots == [tmp_path / "Models"]
