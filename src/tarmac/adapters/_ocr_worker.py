"""Isolated local GLM-OCR runner."""
import json
import os
import sys
import time
import warnings
from pathlib import Path


def main() -> None:
    os.environ.setdefault("PYTORCH_ENABLE_MPS_FALLBACK", "1")
    import torch
    from PIL import Image
    from transformers import AutoProcessor, GlmOcrForConditionalGeneration

    model_path, output = sys.argv[1:]
    args = json.load(sys.stdin)
    started = time.monotonic()
    device = args["device"]
    if device == "auto":
        device = "mps" if torch.backends.mps.is_available() else "cpu"
    with warnings.catch_warnings():
        warnings.simplefilter("error", Image.DecompressionBombWarning)
        with Image.open(args["path"]) as source:
            image = source.convert("RGB")
    processor = AutoProcessor.from_pretrained(model_path, local_files_only=True)
    messages = [{"role": "user", "content": [
        {"type": "image", "image": image}, {"type": "text", "text": args["prompt"]},
    ]}]
    inputs = processor.apply_chat_template(
        messages, tokenize=True, add_generation_prompt=True, return_dict=True, return_tensors="pt",
    ).to(device)
    model = GlmOcrForConditionalGeneration.from_pretrained(
        model_path, local_files_only=True, dtype=torch.float16 if device == "mps" else torch.float32,
    ).to(device).eval()
    with torch.inference_mode():
        tokens = model.generate(**inputs, max_new_tokens=args["max_tokens"], do_sample=False)
    text = processor.batch_decode(tokens[:, inputs.input_ids.shape[1]:], skip_special_tokens=True)[0]
    Path(output).write_text(json.dumps({
        "text": text.strip(), "device": device, "elapsed_sec": time.monotonic() - started,
    }, ensure_ascii=False), encoding="utf-8")


if __name__ == "__main__":
    main()
