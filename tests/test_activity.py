import asyncio
from urllib.parse import quote

import httpx

from tarmac.gateway.app import create_app


async def test_concurrent_activity_tracks_only_admitted_requests(config, catalog, registry, guard, memory, mock):
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    queues = {name: asyncio.Event() for name in ("alpha", "beta")}
    admitted = asyncio.Event()
    calls = []
    invoke = mock.invoke

    async def hold(model, request):
        name = request.payload["messages"][-1]["content"]
        calls.append(name)
        if len(calls) == 2:
            admitted.set()
        await queues[name].wait()
        return await invoke(model, request)

    mock.invoke = hold
    await app.state.jobs.init()
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://localhost",
                                 trust_env=False) as client:
        def start(name, headers):
            return asyncio.create_task(client.post("/v1/chat/completions", headers=headers, json={
                "model": "warm-a", "messages": [{"role": "user", "content": name}]}))

        one = start("alpha", {"X-Tarmac-Source": "orca-pi", "X-Tarmac-Title": quote("交接"),
                              "X-Tarmac-Session": "session-a"})
        two = start("beta", {})
        try:
            await asyncio.wait_for(admitted.wait(), 5)
            data = (await client.get("/api/activity")).json()
            assert len({r["id"] for r in data["active"]}) == 2
            assert {(r["source"], r["title"], r["state"]) for r in data["active"]} == {
                ("orca-pi", "交接", "running"), ("unknown", "", "running")}
            assert not data["idle"] and not data["recent"] and "alpha" not in str(data)
            queues["alpha"].set()
            await one
            data = (await client.get("/api/activity")).json()
            assert [r["source"] for r in data["active"]] == ["unknown"]
            assert data["recent"][0]["session"] == "session-a"
            two.cancel()
        finally:
            for event in queues.values():
                event.set()
            await asyncio.gather(one, two, return_exceptions=True)
        data = (await client.get("/api/activity")).json()
        assert data["active"] == [] and data["idle"] == ["warm-a"]
        assert {r["state"] for r in data["recent"]} == {"interrupted", "ended"}


async def test_queue_keeps_submitter_across_claim(config, catalog, registry, guard, memory):
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    await app.state.jobs.init()
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://localhost",
                                 trust_env=False) as client:
        job = (await client.post("/api/jobs", headers={"X-Tarmac-Source": "background-worker",
                                 "X-Tarmac-Title": quote("检测单")}, json={
            "model_id": "warm-a", "payload": {"messages": [{"role": "tool", "content": "private-output"}]},
            "priority": 9})).json()
        queued = (await client.get("/api/activity")).json()["active"][0]
        assert (queued["id"], queued["priority"], queued["state"]) == (job["id"], 9, "queued")
        await app.state.worker._execute(await app.state.jobs.claim_next())
        data = (await client.get("/api/activity")).json()
        assert not data["active"] and "private-output" not in str(data)
        row = data["recent"][0]
        assert (row["source"], row["title"], row["operation"], row["id"]) == ("background-worker", "检测单", "工具续答", job["id"])
