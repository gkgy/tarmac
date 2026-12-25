import json
from pathlib import Path
from tempfile import TemporaryDirectory

from tarmac.adapters._chat import ChatAdapter, ChatServer, loopback_origin
from tarmac.adapters._local import reserve_managed_port
from tarmac.config import StorageConfig
from tarmac.core.scheduler import AdapterOperationError
from tarmac.models import ModelSpec

CONTROL = Path("/Applications/Strata.app/Contents/Resources/control")


class StrataAdapter(ChatAdapter):
    name = "strata"

    def __init__(self, storage_cfg: StorageConfig):
        super().__init__(storage_cfg)
        self._configs: dict[str, TemporaryDirectory] = {}

    async def start(self, model: ModelSpec) -> None:
        config = model.engine_config
        if "base_url" in config:
            server = ChatServer(loopback_origin(config["base_url"], model), config.get("model_name", model.id))
            await self.wait_ready(model, server)
            self._servers[model.id] = server
            return

        source = Path(config.get("config_file", "")).expanduser()
        try:
            if model.source == "strata" and not config.get("config_file"):
                binaries = sorted((CONTROL.parent / "engine-bundle").glob("*/strata"))
                if model.path.suffix == ".strata":
                    binaries = sorted((Path.home() / ".local/share/strata/components/shapes").glob("*/engine/*/strata-inkling"))
                if not binaries:
                    raise AdapterOperationError(f"{model.id}: install the Strata engine for {model.path.suffix}")
                settings = {"exe": str(binaries[-1]), "args": ["--native", str(model.path)],
                            "tokenizer": str(model.path.parent), "cwd": str(CONTROL), "backend": "metal"}
            else:
                settings = json.loads(source.read_text(encoding="utf-8-sig"))
            if not isinstance(settings, dict):
                raise TypeError("expected a config object")
        except (OSError, ValueError, TypeError) as exc:
            raise AdapterOperationError(f"{model.id}: could not read Strata config at {source}") from exc

        with reserve_managed_port() as port:
            logs = self.output_directory("logs")
            temp = TemporaryDirectory(dir=self.output_directory("tmp"), prefix="strata-")
            try:
                path = Path(temp.name) / "config.json"
                # Do not inherit hooks that can operate on existing engines or credentials.
                for key in ("before_load", "mcp_config", "api_key", "slot_save_path", "shared_path"):
                    settings.pop(key, None)
                alias = config.get("model_name", settings.get("model_name", model.id))
                settings.update(
                    model_name=alias, host="127.0.0.1", port=port,
                    log=str(logs / f"strata-engine-{Path(temp.name).name}.log"), open_browser=False,
                )
                path.write_text(json.dumps(settings), encoding="utf-8")
                poly_root = config.get("polystrata_root")
                control = Path(poly_root).expanduser() if poly_root else CONTROL
                python = control / (".venv/bin/python" if poly_root else "python/bin/python3.12")
                args = [
                    str(python), str(control / "serve/server.py"),
                    "--engine", "strata", "--config", str(path), "--host", "127.0.0.1",
                    "--port", str(port), "--idle-unload", "600",
                ]
                if not poly_root:
                    args.extend(["--no-api-key", "--offline"])
                await self.start_managed(
                    model, ChatServer(f"http://127.0.0.1:{port}", alias), args,
                    cwd=control, extra_env={"PYTHONPATH": str(control), "PYTHONDONTWRITEBYTECODE": "1"},
                )
            except BaseException:
                temp.cleanup()
                raise
            self._configs[model.id] = temp

    async def stop(self, model: ModelSpec) -> None:
        await super().stop(model)
        if temp := self._configs.pop(model.id, None):
            temp.cleanup()
