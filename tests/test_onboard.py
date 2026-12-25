import json

import pytest

from tarmac.config import recommended_memory
from tarmac.registry.onboard import discover


@pytest.mark.parametrize("physical", [16, 24, 32, 64, 128, 192])
def test_budget(physical):
    memory = recommended_memory(physical)
    assert 3 <= memory.micro_budget_gb <= memory.soft_budget_gb < memory.hard_budget_gb < physical


def test_split_and_incomplete_cache(tmp_path):
    root = tmp_path / "Models"
    root.mkdir()
    for part in (1, 2):
        (root / f"tiny-Q4_K_M-{part:05}-of-00002.gguf").write_bytes(b"x" * part)
    (root / "bad-00001-of-00002.gguf").write_bytes(b"x")
    hf = tmp_path / ".cache/huggingface/hub/models--a--test/snapshots/abc"
    hf.mkdir(parents=True)
    (hf / "config.json").write_text(json.dumps({"model_type": "llama"}))
    items = discover(home=tmp_path, volumes=[], live=False)["candidates"]
    assert [(i["source"], i["bytes"], i["quantization"]) for i in items] == [("gguf", 3, "Q4_K_M")]

