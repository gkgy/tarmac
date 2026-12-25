import json
from pathlib import Path
from tempfile import TemporaryDirectory

from tarmac.adapters._audio import AudioAdapter
from tarmac.adapters.base import ProgressCallback
from tarmac.core.scheduler import AdapterOperationError
from tarmac.models import InvokeRequest, InvokeResult, Modality, ModelSpec


class FasterWhisperAdapter(AudioAdapter):
    name = "faster_whisper"
    supported_modalities = frozenset({Modality.ASR})

    async def invoke(
        self, model: ModelSpec, request: InvokeRequest, *, progress: ProgressCallback | None = None,
    ) -> InvokeResult:
        payload = request.payload
        audio = payload.get("audio")
        source = payload.get("path")
        if (audio is None) == (source is None) or (audio is not None and not isinstance(audio, bytes)):
            raise AdapterOperationError(f"{model.id}: provide a local path or raw audio bytes")
        with TemporaryDirectory(dir=self.output_directory("tmp"), prefix="whisper-") as temp:
            directory = Path(temp)
            if audio is not None:
                suffix = Path(payload.get("filename") or "input.wav").suffix
                path = directory / f"input{suffix}"
                path.write_bytes(audio)
            else:
                path = Path(source).expanduser()
                if not path.is_file():
                    raise AdapterOperationError(f"{model.id}: audio file not found: {path}")
            output = directory / "transcript.json"
            args = {"path": str(path.resolve())}
            for key in ("language", "task", "beam_size"):
                if key in payload:
                    args[key] = payload[key]
            if progress:
                await progress(None, "transcribing")
            await self.run_audio(model, "asr", output, args, fallback=True)
            return InvokeResult(data=json.loads(output.read_text(encoding="utf-8")))
