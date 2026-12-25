import os
import sys
from pathlib import Path

from mcp import ClientSession, StdioServerParameters
from mcp.client.stdio import stdio_client


async def test_isolated_cli_stdio_scan_onboard_status_policy(tmp_path):
    home = tmp_path / "user"
    directory = home / "Models"
    directory.mkdir(parents=True)
    file = directory / "stdio-fixture-Q4.gguf"
    file.write_bytes(b"fixture")
    env = dict(os.environ, HOME=str(home), TARMAC_CONFIG_DIR=str(home / ".tarmac"),
               TARMAC_RUNTIME_DIR=str(home / "runtime"))
    src_root = str(Path(__file__).resolve().parents[1] / "src")
    env["PYTHONPATH"] = f"{src_root}:{env['PYTHONPATH']}" if env.get("PYTHONPATH") else src_root
    server = StdioServerParameters(
        command=sys.executable,
        args=["-c", "from tarmac.cli import app; app()", "mcp", "--direct"],
        env=env,
        cwd=home,
    )
    async with stdio_client(server) as (read, write), ClientSession(read, write) as client:
        init = await client.initialize()
        assert init.serverInfo.name == "Tarmac"
        assert "tarmac_configure_naming" in {t.name for t in (await client.list_tools()).tools}
        async def call(tool, **kwargs):
            result = await client.call_tool(tool, kwargs)
            assert not result.isError, result.content
            return result.structuredContent
        scan = await call("tarmac_scan_models", sources=["gguf"])
        model_id = next(m["id"] for m in scan["candidates"] if m["path"] == str(file))
        onboard = await call("tarmac_onboard_models", ids=[model_id], sources=["gguf"])
        assert onboard["added"] == [model_id]
        assert (await call("tarmac_status"))["version"] == "0.7.6"
        assert (await call("tarmac_set_model_policy", model_id=model_id, policy="background"))["policy"] == "background"
        model = (await call("tarmac_list_models"))["data"][0]
        assert model["policy"] == "background" and not model["loaded"]

