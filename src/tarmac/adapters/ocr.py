import json
import sys
from pathlib import Path
from tempfile import TemporaryDirectory

from tarmac.adapters._local import CommandAdapter
from tarmac.adapters.base import ProgressCallback
from tarmac.core.scheduler import AdapterOperationError
from tarmac.models import InvokeRequest, InvokeResult, Modality, ModelSpec

WORKER = Path(__file__).with_name("_ocr_worker.py")


class OcrAdapter(CommandAdapter):
    name = "ocr"
    supported_modalities = frozenset({Modality.OCR})

    async def invoke(
        self, model: ModelSpec, request: InvokeRequest, *, progress: ProgressCallback | None = None,
    ) -> InvokeResult:
        payload = request.payload
        image, source = payload.get("image"), payload.get("path")
        prompt = payload.get("prompt", "Text Recognition:")
        if (image is None) == (source is None) or (image is not None and not isinstance(image, bytes)):
            raise AdapterOperationError(f"{model.id}: provide a local image path or uploaded image")
        if not isinstance(prompt, str) or not prompt.strip():
            raise AdapterOperationError(f"{model.id}: OCR prompt must be a nonempty string")
        with TemporaryDirectory(dir=self.output_directory("tmp"), prefix="ocr-") as temp:
            directory = Path(temp)
            if image is not None:
                path = directory / "input"
                path.write_bytes(image)
            else:
                if not isinstance(source, str):
                    raise AdapterOperationError(f"{model.id}: invalid OCR image path")
                path = Path(source).expanduser().resolve()
                if not path.is_file():
                    raise AdapterOperationError(f"{model.id}: OCR image file not found: {path}")
            output = directory / "result.json"
            config = model.engine_config
            executable = str(Path(config.get("python_executable", sys.executable)).expanduser())
            args = {"path": str(path), "prompt": prompt, "device": config.get("device", "auto"),
                    "max_tokens": config.get("max_tokens", 1024)}
            if progress:
                await progress(None, "recognizing text")
            await self.run_command(
                model, [executable, str(WORKER), str(model.path), str(output)],
                stdin=json.dumps(args).encode("utf-8"),
            )
            try:
                data = json.loads(output.read_text(encoding="utf-8"))
                if not isinstance(data.get("text"), str):
                    raise TypeError("expected OCR text")
                return InvokeResult(data=data)
            except (OSError, ValueError, AttributeError, TypeError) as exc:
                raise AdapterOperationError(f"{model.id}: invalid OCR worker result at {output}") from exc
