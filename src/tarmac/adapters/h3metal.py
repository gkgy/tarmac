import base64
import re
import struct
import time
from pathlib import Path
from secrets import randbelow
from uuid import uuid4

from tarmac.adapters._local import CommandAdapter
from tarmac.adapters.base import ProgressCallback
from tarmac.core.scheduler import AdapterOperationError
from tarmac.models import InvokeRequest, InvokeResult, Modality, ModelSpec


class H3MetalAdapter(CommandAdapter):
    name = "h3metal"
    supported_modalities = frozenset({Modality.IMAGE})

    async def invoke(
        self, model: ModelSpec, request: InvokeRequest, *, progress: ProgressCallback | None = None,
    ) -> InvokeResult:
        payload = request.payload
        directory = self.output_directory("images")
        destination = directory / f"{uuid4()}.png"
        executable = Path(model.engine_config.get("executable", "~/.local/bin/h3metal")).expanduser()
        size = payload.get("size", "2048x2048")
        count = int(payload.get("n", 1))
        if count < 1:
            raise AdapterOperationError(f"{model.id}: n must be positive")
        args = [
            str(executable), "generate", "-p", str(payload["prompt"]), "-s", str(size),
            "-o", str(destination), "--model", str(model.engine_config.get("model", model.path)),
        ]
        for key, flag in (("seed", "--seed"), ("steps", "--steps"), ("min_area", "--min-area")):
            if key in payload:
                args.extend((flag, str(payload[key])))
        references = payload.get("image", payload.get("reference_paths", []))
        if isinstance(references, str):
            references = [references]
        for reference in references:
            args.extend(("-i", str(reference)))
        paths = [destination]
        if count > 1:
            args.extend(("-n", str(count)))
            if "seed" in payload:
                seed = int(payload["seed"])
            else:
                seed = randbelow(2**31)
                args.extend(("--seed", str(seed)))
            paths = [destination.with_stem(f"{destination.stem}_{seed + index}") for index in range(count)]
        started = time.monotonic()
        last_step = 0
        image = 0

        async def report(output: bytes) -> None:
            nonlocal last_step, image
            for step, total in re.findall(rb"denoising\s+(\d+)/(\d+)", output):
                current, steps = int(step), int(total)
                if current < last_step or (current == steps == 1 and last_step == 1):
                    image += 1
                last_step = current
                await progress(min(0.99, (image + current / steps) / count), f"denoising {current}/{steps}")

        try:
            if progress:
                await progress(0.0, "loading image model")
            await self.run_command(model, args, on_output=report if progress else None)
            data = []
            for path in paths:
                with path.open("rb") as stream:
                    header = stream.read(24)
                    if len(header) != 24 or header[:8] != b"\x89PNG\r\n\x1a\n" or header[12:16] != b"IHDR":
                        raise AdapterOperationError(f"{model.id}: invalid PNG output at {path}")
                    width, height = struct.unpack(">II", header[16:24])
                    item = {"path": str(path)}
                    if payload.get("response_format") == "b64_json":
                        stream.seek(0)
                        item["b64_json"] = base64.b64encode(stream.read()).decode("ascii")
                data.append(item)
        except BaseException:
            for path in paths:
                path.unlink(missing_ok=True)
            raise
        return InvokeResult(data={
            "data": data, "size": f"{width}x{height}", "elapsed_sec": time.monotonic() - started,
        })
