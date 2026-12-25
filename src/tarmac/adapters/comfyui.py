import asyncio
import json
import logging
import time
from copy import deepcopy
from dataclasses import dataclass
from pathlib import Path
from uuid import UUID, uuid4

import httpx

from tarmac.adapters._chat import ChatServer, ManagedHttpAdapter
from tarmac.adapters._local import reserve_managed_port
from tarmac.adapters.base import ProgressCallback
from tarmac.core.scheduler import AdapterOperationError
from tarmac.models import InvokeRequest, InvokeResult, Modality, ModelSpec

logger = logging.getLogger(__name__)


@dataclass(kw_only=True)
class ComfyServer(ChatServer):
    user_directory: Path


class ComfyUiAdapter(ManagedHttpAdapter):
    name = "comfyui"
    supported_modalities = frozenset({Modality.IMAGE, Modality.VIDEO})
    ready_endpoint = "/system_stats"

    async def start(self, model: ModelSpec) -> None:
        config = model.engine_config
        home = Path(config.get("installation", "~/AI/ComfyUI")).expanduser().resolve()
        extra_paths = Path(config.get("extra_model_paths", home / "extra_model_paths.yaml")).expanduser()
        if not model.path.is_dir() or not extra_paths.is_file():
            raise AdapterOperationError(f"{model.id}: ComfyUI needs a model directory and {extra_paths}")
        with reserve_managed_port() as port:
            user_directory = self.output_directory(f"tmp/comfyui-user/{uuid4()}")
            args = [
                str(home / ".venv/bin/python"), str(home / "main.py"), "--listen", "127.0.0.1",
                "--port", str(port), "--extra-model-paths-config", str(extra_paths.resolve()),
                "--models-directory", str(model.path.resolve()),
                "--output-directory", str(self.output_directory("comfyui")),
                "--temp-directory", str(self.output_directory("tmp/comfyui")),
                "--input-directory", str(self.output_directory("tmp/comfyui-in")),
                "--user-directory", str(user_directory),
                # An implicit database URL asks ComfyUI to migrate its existing user DB.
                "--database-url", "sqlite:///:memory:",
                "--disable-api-nodes", "--disable-all-custom-nodes",
            ]
            if nodes := config.get("whitelist_custom_nodes"):
                if not isinstance(nodes, list) or any(
                    not isinstance(node, str) or not node or node.startswith("-") or Path(node).name != node
                    for node in nodes
                ):
                    raise AdapterOperationError(f"{model.id}: whitelist_custom_nodes must contain node folder names")
                args += ["--whitelist-custom-nodes", *nodes]
            await self.start_managed(
                model, ComfyServer(f"http://127.0.0.1:{port}", model.id, user_directory=user_directory), args,
                cwd=home, extra_env={"PYTHONDONTWRITEBYTECODE": "1",
                                     "PYTORCH_ENABLE_MPS_FALLBACK": "1"},
            )

    async def _ready(self, model: ModelSpec, server: ChatServer) -> bool:
        if not isinstance(server, ComfyServer) or server.process is None or server.process.returncode is not None:
            return False
        try:
            async with httpx.AsyncClient(trust_env=False, timeout=2) as client:
                response = await client.get(server.url + self.ready_endpoint)
            if response.is_success:
                # Confirm the listening instance owns this launch's unique user directory.
                return str(server.user_directory) in response.json()["system"]["argv"]
        except (httpx.RequestError, ValueError, KeyError, TypeError):
            return False
        return False

    @staticmethod
    def _workflow(model: ModelSpec, payload: dict) -> dict:
        try:
            source = payload.get("workflow")
            path = payload.get("workflow_path")
            if (source is None) == (path is None):
                raise ValueError("provide one of workflow or workflow_path")
            if path is not None:
                source = json.loads(Path(path).expanduser().read_text(encoding="utf-8"))
            if not isinstance(source, dict) or not source:
                raise ValueError("expected a nonempty workflow object")
            workflow = deepcopy(source)
            for node_id, changes in payload.get("overrides", {}).items():
                if not isinstance(changes, dict):
                    raise TypeError(f"overrides for node {node_id} must be an object")
                inputs = workflow[node_id]["inputs"]
                inputs.update(changes)
            return workflow
        except (AttributeError, OSError, ValueError, TypeError, KeyError) as exc:
            raise AdapterOperationError(f"{model.id}: invalid ComfyUI workflow: {exc}") from exc

    @staticmethod
    def _artifacts(model: ModelSpec, history: dict, root: Path) -> list[dict]:
        files = []
        seen = set()
        for node in history.get("outputs", {}).values():
            for group in node.values():
                if not isinstance(group, list):
                    continue
                for artifact in group:
                    if not isinstance(artifact, dict) or artifact.get("type") != "output":
                        continue
                    path = (root / artifact.get("subfolder", "") / artifact["filename"]).resolve()
                    if not path.is_relative_to(root) or not path.is_file() or not path.stat().st_size:
                        raise AdapterOperationError(f"{model.id}: missing, empty or unsafe ComfyUI output: {path}")
                    if path not in seen:
                        files.append({"path": str(path)})
                        seen.add(path)
        if not files:
            raise AdapterOperationError(f"{model.id}: ComfyUI workflow saved no files in {root}")
        return files

    async def invoke(
        self, model: ModelSpec, request: InvokeRequest, *, progress: ProgressCallback | None = None,
    ) -> InvokeResult:
        server = self._servers.get(model.id)
        if server is None or server.process is None or server.process.returncode is not None:
            raise AdapterOperationError(f"{model.id}: managed ComfyUI is unavailable")
        workflow = self._workflow(model, request.payload)
        output = self.output_directory("comfyui")
        started = time.monotonic()
        prompt_id = None
        finished = False
        async with httpx.AsyncClient(trust_env=False, timeout=15, base_url=server.url) as client:
            try:
                async with asyncio.timeout(float(model.engine_config.get("generation_timeout", 3600))):
                    if progress:
                        await progress(None, "submitting ComfyUI workflow")
                    prompt_id = str(uuid4())
                    response = await client.post("/prompt", json={"prompt": workflow, "prompt_id": prompt_id})
                    if not response.is_success:
                        if response.status_code < 500:
                            prompt_id = None
                        raise AdapterOperationError(
                            f"{model.id}: ComfyUI rejected workflow (HTTP {response.status_code}); "
                            "check the API workflow and node inputs"
                        )
                    accepted_id = response.json()["prompt_id"]
                    UUID(accepted_id)
                    prompt_id = accepted_id
                    if progress:
                        await progress(None, "waiting for ComfyUI workflow")
                    while True:
                        response = await client.get(f"/history/{prompt_id}")
                        response.raise_for_status()
                        history = response.json().get(prompt_id)
                        if history is not None:
                            finished = True
                            status = history.get("status", {})
                            if status.get("status_str") != "success" or not status.get("completed"):
                                raise AdapterOperationError(f"{model.id}: ComfyUI workflow {prompt_id} failed")
                            files = self._artifacts(model, history, output)
                            if progress:
                                await progress(1.0, "ComfyUI outputs verified")
                            return InvokeResult(data={
                                "prompt_id": prompt_id, "data": files, "elapsed_sec": time.monotonic() - started,
                            })
                        await asyncio.sleep(0.5)
            except (httpx.HTTPError, TimeoutError, ValueError, TypeError, AttributeError, KeyError, OSError) as exc:
                raise AdapterOperationError(f"{model.id}: ComfyUI workflow {prompt_id or 'submission'}: {exc}") from exc
            finally:
                if prompt_id is not None and not finished:
                    await self._best_effort(client, model, "/queue", {"delete": [prompt_id]})
                    await self._best_effort(client, model, "/interrupt", {"prompt_id": prompt_id})

    @staticmethod
    async def _best_effort(client: httpx.AsyncClient, model: ModelSpec, endpoint: str, payload: dict) -> None:
        try:
            response = await client.post(endpoint, json=payload, timeout=2)
            response.raise_for_status()
        except httpx.HTTPError as exc:
            logger.warning("%s: ComfyUI %s failed: %s", model.id, endpoint, exc)

    async def stop(self, model: ModelSpec) -> None:
        server = self._servers.get(model.id)
        try:
            if server is not None and await self._ready(model, server):
                async with httpx.AsyncClient(trust_env=False, base_url=server.url) as client:
                    await self._best_effort(client, model, "/free", {"unload_models": True, "free_memory": True})
        finally:
            await super().stop(model)
