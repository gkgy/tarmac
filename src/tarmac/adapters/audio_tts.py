from uuid import uuid4

from tarmac.adapters._audio import AudioAdapter
from tarmac.adapters.base import ProgressCallback
from tarmac.core.scheduler import AdapterOperationError
from tarmac.models import InvokeRequest, InvokeResult, Modality, ModelSpec

DEFAULT_INSTRUCT = "A natural, clear voice with precise articulation and a relaxed pace."


class Qwen3TtsAdapter(AudioAdapter):
    name = "qwen3_tts"
    supported_modalities = frozenset({Modality.TTS})

    async def invoke(
        self, model: ModelSpec, request: InvokeRequest, *, progress: ProgressCallback | None = None,
    ) -> InvokeResult:
        payload = request.payload
        text = payload.get("text", payload.get("input"))
        if not isinstance(text, str) or not text.strip():
            raise AdapterOperationError(f"{model.id}: speech text is required")
        args = {
            "text": text,
            "instruct": payload.get("instruct", payload.get("instructions", DEFAULT_INSTRUCT)),
            "language": payload.get("language", "Auto"),
            "max_tokens": payload.get("max_tokens", 2048),
            "temperature": payload.get("temperature", 0.75),
        }
        if "seed" in payload:
            args["seed"] = payload["seed"]
        path = self.output_directory("audio") / f"{uuid4()}.wav"
        try:
            if progress:
                await progress(None, "synthesizing")
            await self.run_audio(model, "tts", path, args)
            audio = path.read_bytes()
            if len(audio) <= 44 or audio[:4] != b"RIFF" or audio[8:12] != b"WAVE":
                raise AdapterOperationError(f"{model.id}: invalid WAV output at {path}")
        except BaseException:
            path.unlink(missing_ok=True)
            raise
        return InvokeResult(data={"audio": audio, "media_type": "audio/wav", "path": str(path)})
