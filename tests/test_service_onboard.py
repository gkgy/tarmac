import json
from unittest.mock import AsyncMock

import httpx

from tarmac.adapters.local_services import LMStudioAdapter, OllamaAdapter


async def test_ollama_release_is_scoped_to_registered_alias(storage, transport, catalog):
    requests = []

    async def respond(req):
        if req.method == "POST":
            requests.append((req.url.path, json.loads(req.content)))
        return httpx.Response(200, json={"data": []})
    transport(respond)
    model = catalog.models[2].model_copy(update={"engine_config": {"alias": "fixture:q4"}})
    adapter = OllamaAdapter(storage)
    await adapter.start(model)
    await adapter.stop(model)
    assert [(path, data["model"], data["keep_alive"]) for path, data in requests] == [
        ("/api/generate", "fixture:q4", "5m"), ("/api/generate", "fixture:q4", 0)]


async def test_lmstudio_unloads_only_owned_model(storage, monkeypatch, catalog):
    adapter = LMStudioAdapter(storage)
    monkeypatch.setattr(adapter, "_ready", AsyncMock(return_value=True))
    monkeypatch.setattr("shutil.which", lambda _: "/test-bin/lms")
    proc = AsyncMock(returncode=0)
    proc.wait.return_value = 0
    launch = AsyncMock(return_value=proc)
    monkeypatch.setattr("asyncio.create_subprocess_exec", launch)
    model = catalog.models[2].model_copy(update={"engine_config": {"alias": "org/model"}})
    await adapter.start(model)
    await adapter.stop(model)
    assert [c.args for c in launch.call_args_list] == [
        ("/test-bin/lms", "load", "org/model", "--identifier", "org/model"),
        ("/test-bin/lms", "unload", "org/model")]

