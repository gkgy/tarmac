import runpy
from pathlib import Path

import pytest


@pytest.mark.parametrize("data", [b"/Users/private-builder/app", "PrivateSSD".encode("utf-16-le"),
                                  b"-----BEGIN OPENSSH PRIVATE KEY-----\n" + b"x" * 40])
def test_rejects_private_bytes_in_release(tmp_path, data):
    scan = runpy.run_path(str(Path("scripts/build_dmg.py")))["assert_clean"]
    (tmp_path / "binary").write_bytes(b"\0" + data)
    with pytest.raises(ValueError, match="Private data"):
        scan(tmp_path, ["/Users/private-builder", "PrivateSSD"])

