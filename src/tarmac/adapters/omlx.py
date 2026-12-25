import json
import logging
from pathlib import Path
from tempfile import NamedTemporaryFile
from urllib.parse import quote, urlsplit

import httpx

from tarmac.adapters._chat import ChatAdapter, ChatServer
from tarmac.adapters._local import reserve_managed_port
from tarmac.core.scheduler import AdapterOperationError
from tarmac.models import ModelSpec

logger = logging.getLogger(__name__)


class OmlxAdapter(ChatAdapter):
    name = "omlx"

    def headers(self, model: ModelSpec, server: ChatServer) -> dict[str, str]:
        if server.process is not None or not model.engine_config.get("read_api_key", True):
            return {}
        path = Path(model.engine_config.get("api_key_file") or model.engine_config.get("settings_file", "~/.omlx/settings.json")).expanduser()
        try:
            settings = json.loads(path.read_text(encoding="utf-8"))
            key = settings.get("auth", {}).get("api_key") or settings.get("api_key")
        except FileNotFoundError:
            return {}
        except (OSError, ValueError, AttributeError) as exc:
            raise AdapterOperationError(f"{model.id}: unable to read oMLX settings at {path}") from exc
        if not isinstance(key, str) or not key:
            return {}
        return {"Authorization": f"Bearer {key}"}

    def _set_context_window(self, model: ModelSpec, state: Path, alias: str) -> None:
        path = state / "model_settings.json"
        limit = model.engine_config.get("context_size")
        try:
            settings = json.loads(path.read_bytes()) if path.exists() else {"version": 1, "models": {}}
            entry = settings.setdefault("models", {}).setdefault(alias, {})
            if entry.get("max_context_window") == limit:
                return
            if limit is None:
                entry.pop("max_context_window", None)
            elif type(limit) is int and limit > 0:
                entry["max_context_window"] = limit
            else:
                raise ValueError("context_size must be a positive integer")
            with NamedTemporaryFile("w", dir=state, delete=False) as output:
                json.dump(settings, output)
            Path(output.name).replace(path)
        except (AttributeError, OSError, TypeError, ValueError) as exc:
            raise AdapterOperationError(f"{model.id}: cannot configure oMLX context at {path}") from exc

    async def start(self, model: ModelSpec) -> None:
        cfg = model.engine_config
        alias = cfg.get("alias", model.path.name)
        if base_url := cfg.get("base_url"):
            url = urlsplit(base_url)
            if (
                url.scheme not in {"http", "https"} or url.hostname not in {"127.0.0.1", "localhost", "::1"}
                or url.username is not None or url.password is not None or url.query or url.fragment
                or url.path not in {"", "/"}
            ):
                raise AdapterOperationError(f"{model.id}: oMLX base_url must be a loopback origin")
            server = ChatServer(base_url.rstrip("/"), alias)
            try:
                await self.wait_ready(model, server)
            except AdapterOperationError as exc:
                raise AdapterOperationError(f"{model.id}: oMLX at {server.url}: {exc}") from exc
            self._servers[model.id] = server
            return
        if not model.path.is_dir():
            raise AdapterOperationError(f"{model.id}: oMLX model directory not found: {model.path}")
        root = Path(cfg.get("model_dir", model.path.parent)).expanduser()
        with reserve_managed_port() as port:
            state = self.output_directory(f"omlx-state/{port}")
            self._set_context_window(model, state, alias)
            executable = str(Path(cfg.get("executable", "~/.omlx/bin/omlx")).expanduser())
            args = [
                executable, "serve", "--host", "127.0.0.1", "--port", str(port),
                "--model-dir", str(root), "--base-path", str(state),
                "--no-hf-cache", "--max-concurrent-requests", "1",
            ]
            await self.start_managed(model, ChatServer(f"http://127.0.0.1:{port}", alias), args)

    async def stop(self, model: ModelSpec) -> None:
        server = self._servers.get(model.id)
        if server is None:
            return
        try:
            if server.process is None or server.process.returncode is None:
                async with httpx.AsyncClient(trust_env=False, timeout=30) as client:
                    response = await client.post(
                        f"{server.url}/v1/models/{quote(server.alias, safe='')}/unload",
                        headers=self.headers(model, server),
                    )
                # oMLX answers 404 when the model was never loaded or was already evicted.
                if not response.is_success and response.status_code != 404:
                    raise AdapterOperationError(
                        f"{model.id}: oMLX unload returned HTTP {response.status_code} at {server.url}"
                    )
        except (httpx.RequestError, AdapterOperationError) as exc:
            if server.process is None:
                raise AdapterOperationError(f"{model.id}: oMLX unload failed at {server.url}: {exc}") from exc
            logger.warning("%s: oMLX HTTP unload failed before stopping its managed process: %s", model.id, exc)
        finally:
            if server.process is not None:
                await super().stop(model)
        if server.process is None:
            await super().stop(model)
