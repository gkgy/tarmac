"""Standalone entry point, run with an engine's Python environment."""

import json
import sys
import wave
from itertools import chain
from pathlib import Path


def decode_audio_legacy_pyav(path: str, sampling_rate: int):
    import av
    import numpy as np

    resampler = av.AudioResampler(format="s16", layout="mono", rate=sampling_rate)
    with av.open(path, mode="r") as container:
        chunks = [
            pcm.to_ndarray().reshape(-1)
            for frame in chain(container.decode(audio=0), [None])
            for pcm in resampler.resample(frame)
        ]
    if not chunks:
        raise ValueError("No audio samples found")
    return np.concatenate(chunks).astype(np.float32) / 32768


def transcribe(model_path: str, output: Path, payload: dict) -> None:
    from faster_whisper import WhisperModel

    model = WhisperModel(model_path, device="cpu", compute_type="int8", local_files_only=True)
    path = payload.pop("path")
    try:
        segments, info = model.transcribe(path, **payload)
    except TypeError as exc:
        # Some installed PyAV builds do not accept faster-whisper's metadata_errors keyword.
        if "unexpected keyword argument 'metadata_errors'" not in str(exc):
            raise
        audio = decode_audio_legacy_pyav(path, model.feature_extractor.sampling_rate)
        segments, info = model.transcribe(audio, **payload)
    rows = [{"start": s.start, "end": s.end, "text": s.text} for s in segments]
    output.write_text(json.dumps({
        "text": "".join(row["text"] for row in rows).strip(),
        "language": info.language,
        "segments": rows,
    }, ensure_ascii=False), encoding="utf-8")


def synthesize(model_path: str, output: Path, payload: dict) -> None:
    import mlx.core as mx
    import numpy as np
    from mlx_audio.tts.utils import load_model

    model = load_model(model_path)
    seed = payload.pop("seed", None)
    if seed is not None:
        mx.random.seed(seed)
    chunks = list(model.generate_voice_design(**payload, verbose=False))
    if not chunks:
        raise RuntimeError("VoiceDesign returned no audio")
    audio = np.concatenate([np.asarray(chunk.audio).reshape(-1) for chunk in chunks])
    if not audio.size or not np.isfinite(audio).all():
        raise RuntimeError("VoiceDesign returned invalid samples")
    peak = float(np.max(np.abs(audio)))
    if peak < 0.01:
        raise RuntimeError("VoiceDesign returned silent audio")
    pcm = (np.clip(audio * (0.8 / peak), -1, 1) * 32767).astype("<i2")
    with wave.open(str(output), "wb") as stream:
        stream.setnchannels(1)
        stream.setsampwidth(2)
        stream.setframerate(chunks[0].sample_rate)
        stream.writeframes(pcm.tobytes())


if __name__ == "__main__":
    _, operation, model_path, output_path = sys.argv
    handler = {"asr": transcribe, "tts": synthesize}[operation]
    handler(model_path, Path(output_path), json.load(sys.stdin))
