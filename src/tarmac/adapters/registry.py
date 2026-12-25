from tarmac.adapters.base import EngineAdapter
from tarmac.config import StorageConfig


class AdapterUnavailableError(LookupError):
    pass


class AdapterRegistry:
    def __init__(self):
        self._adapters: dict[str, EngineAdapter] = {}

    def register(self, adapter: EngineAdapter) -> None:
        if adapter.name in self._adapters:
            raise ValueError(f"Adapter already registered: {adapter.name}")
        self._adapters[adapter.name] = adapter

    def get(self, engine: str) -> EngineAdapter:
        try:
            return self._adapters[engine]
        except KeyError:
            raise AdapterUnavailableError(f"No adapter registered for engine {engine}") from None


def build_default_adapters(storage_cfg: StorageConfig) -> AdapterRegistry:
    from tarmac.adapters.audio_asr import FasterWhisperAdapter
    from tarmac.adapters.audio_tts import Qwen3TtsAdapter
    from tarmac.adapters.comfyui import ComfyUiAdapter
    from tarmac.adapters.h3capp import H3cAppAdapter
    from tarmac.adapters.h3metal import H3MetalAdapter
    from tarmac.adapters.llama_cpp import LlamaCppAdapter
    from tarmac.adapters.local_services import LMStudioAdapter, OllamaAdapter
    from tarmac.adapters.ocr import OcrAdapter
    from tarmac.adapters.omlx import OmlxAdapter
    from tarmac.adapters.splash import SplashAdapter
    from tarmac.adapters.strata import StrataAdapter

    registry = AdapterRegistry()
    for adapter in (
        LlamaCppAdapter, OmlxAdapter, H3MetalAdapter, FasterWhisperAdapter, Qwen3TtsAdapter, H3cAppAdapter,
        OllamaAdapter, LMStudioAdapter, StrataAdapter, SplashAdapter, ComfyUiAdapter, OcrAdapter,
    ):
        registry.register(adapter(storage_cfg))
    return registry
