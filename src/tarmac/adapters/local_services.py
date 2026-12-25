import asyncio
import shutil
from pathlib import Path

import httpx

from tarmac.adapters._chat import ChatAdapter, ChatServer
from tarmac.core.scheduler import AdapterOperationError


class LocalServiceAdapter(ChatAdapter):
    ready_endpoint = "/v1/models"

    async def start(self, model):
        alias = model.engine_config["alias"]
        server = ChatServer(f"http://127.0.0.1:{self.port}", alias)
        if not await self._ready(model, server):
            raise AdapterOperationError(f"{model.id}: start the local {self.name} server on port {self.port}")
        await self.load_weights(server)
        self._servers[model.id] = server

    async def stop(self, model):
        if server := self._servers.get(model.id):
            await self.release_weights(server)
        await super().stop(model)


class OllamaAdapter(LocalServiceAdapter):
    name = "ollama"
    port = 11434

    async def keep_alive(self, server, duration):
        try:
            async with httpx.AsyncClient(trust_env=False, timeout=180) as client:
                response = await client.post(server.url + "/api/generate", json={
                    "model": server.alias, "keep_alive": duration, "stream": False})
                response.raise_for_status()
        except httpx.HTTPError as exc:
            raise AdapterOperationError(f"Ollama {server.alias}: {exc}") from exc

    async def load_weights(self, server):
        await self.keep_alive(server, "5m")

    async def release_weights(self, server):
        await self.keep_alive(server, 0)


class LMStudioAdapter(LocalServiceAdapter):
    name = "lmstudio"
    port = 1234

    async def command(self, action, alias):
        binary = shutil.which("lms") or str(Path.home() / ".lmstudio/bin/lms")
        if alias.startswith("-"):
            raise AdapterOperationError("Invalid LM Studio model identifier")
        args = [binary, action, alias]
        if action == "load":
            args += ["--identifier", alias]
        process = await asyncio.create_subprocess_exec(*args, stdout=asyncio.subprocess.DEVNULL,
                                                       stderr=asyncio.subprocess.DEVNULL)
        try:
            async with asyncio.timeout(180):
                if await process.wait():
                    raise AdapterOperationError(f"lms {action} failed for {alias}")
        finally:
            if process.returncode is None:
                process.terminate()
                await process.wait()

    async def load_weights(self, server):
        await self.command("load", server.alias)

    async def release_weights(self, server):
        await self.command("unload", server.alias)

