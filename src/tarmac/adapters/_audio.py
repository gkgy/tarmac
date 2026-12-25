import json
import sys
from pathlib import Path

from tarmac.adapters._local import CommandAdapter
from tarmac.models import ModelSpec

LOCAL_AUDIO_PYTHON = Path("~/.local/share/tarmac/audio-venv/bin/python").expanduser()
WORKER = Path(__file__).with_name("_audio_worker.py")


class AudioAdapter(CommandAdapter):
    def python_executable(self, model: ModelSpec, *, fallback: bool = False) -> str:
        default = sys.executable if fallback and not LOCAL_AUDIO_PYTHON.is_file() else LOCAL_AUDIO_PYTHON
        return str(Path(model.engine_config.get("python_executable", default)).expanduser())

    async def run_audio(
        self, model: ModelSpec, operation: str, output: Path, payload: dict, *, fallback: bool = False,
    ) -> None:
        await self.run_command(
            model, [self.python_executable(model, fallback=fallback), str(WORKER), operation,
                    str(model.path), str(output)], stdin=json.dumps(payload).encode("utf-8"),
        )
