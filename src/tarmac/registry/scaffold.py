"""Generate a local adapter, a contract test, and paste-ready registration."""

import keyword
import os
import re
from contextlib import ExitStack
from dataclasses import dataclass
from pathlib import Path
from tempfile import TemporaryDirectory
from textwrap import dedent

from tarmac.models import Modality

IDENTIFIER = re.compile(r"[a-z][a-z0-9]*(?:_[a-z0-9]+)*", re.ASCII)


@dataclass(frozen=True)
class AdapterScaffold:
    files: dict[Path, str]
    catalog_snippet: str
    registry_snippet: str


def _adapter(engine: str, class_name: str, modality: Modality) -> str:
    return dedent(f'''\
        """Attach to a local {engine} server. Adapt /health and /invoke to its API."""

        import httpx

        from tarmac.adapters._chat import ChatServer, ManagedHttpAdapter, loopback_origin
        from tarmac.adapters.base import ProgressCallback
        from tarmac.core.scheduler import AdapterOperationError
        from tarmac.models import InvokeRequest, InvokeResult, Modality, ModelSpec


        class {class_name}(ManagedHttpAdapter):
            name = "{engine}"
            supported_modalities = frozenset({{Modality.{modality.name}}})
            include_startup_log = False

            async def start(self, model: ModelSpec) -> None:
                self.environment()  # Validates the SSD and supplies isolated cache/temp paths.
                if not model.path.exists():
                    raise AdapterOperationError(f"{{model.id}}: model path unavailable")
                url = loopback_origin(model.engine_config.get("base_url", ""), model)
                server = ChatServer(url, model.id)
                await self.wait_ready(model, server)
                # For a managed server, use start_managed with SSD-backed output, user
                # state and an isolated database. Inherited stop only terminates its PID.
                self._servers[model.id] = server

            async def invoke(
                self, model: ModelSpec, request: InvokeRequest, *, progress: ProgressCallback | None = None,
            ) -> InvokeResult:
                server = self._servers.get(model.id)
                if server is None:
                    raise AdapterOperationError(f"{{model.id}}: {engine} is not loaded")
                if progress:
                    await progress(None, "generating")
                try:
                    async with httpx.AsyncClient(trust_env=False, timeout=60) as client:
                        response = await client.post(f"{{server.url}}/invoke", json=request.payload)
                        response.raise_for_status()
                        data = response.json()
                except (httpx.HTTPError, ValueError) as exc:
                    raise AdapterOperationError(f"{{model.id}}: {engine} request failed") from exc
                if not isinstance(data, dict):
                    raise AdapterOperationError(f"{{model.id}}: {engine} must return a JSON object")
                return InvokeResult(data=data)
        ''')


def _test(engine: str, class_name: str, modality: Modality) -> str:
    return dedent(f'''\
        import httpx

        from tarmac.adapters.{engine} import {class_name}
        from tarmac.models import InvokeRequest, Modality, ModelSpec


        async def test_{engine}_local_contract(storage, transport):
            async def handle(request):
                if request.url.path == "/health":
                    return httpx.Response(200)
                assert request.url.path == "/invoke"
                return httpx.Response(200, json={{"ok": True}})

            calls = transport(handle)
            model = ModelSpec(
                id="{engine}-local", name="{engine}", engine="{engine}", modality=Modality.{modality.name},
                path=storage.models_root, est_ram_gb=1, tier="warm",
                engine_config={{"base_url": "http://127.0.0.1:19190"}},
            )
            adapter = {class_name}(storage)
            await adapter.start(model)
            try:
                assert await adapter.health(model)
                result = await adapter.invoke(model, InvokeRequest(model_id=model.id, payload={{}}))
                assert result.data == {{"ok": True}}
            finally:
                await adapter.stop(model)
            assert not await adapter.health(model)
            assert [request.method for request in calls] == ["GET", "GET", "POST"]
        ''')


def _write(files: dict[Path, str], project_root: Path, *, force: bool) -> None:
    for path in files:
        if path.is_symlink() or not path.parent.resolve().is_relative_to(project_root):
            raise ValueError(f"Scaffold path must stay within the project: {path}")
        if path.exists() and (not force or not path.is_file()):
            raise FileExistsError(f"Scaffold file already exists: {path}")
    with ExitStack() as stack:
        staged = {}
        backups = {}
        for path, contents in files.items():
            path.parent.mkdir(parents=True, exist_ok=True)
            staging = Path(stack.enter_context(TemporaryDirectory(prefix=".tarmac-scaffold-", dir=path.parent)))
            staged[path] = staging / "new"
            staged[path].write_text(contents, encoding="utf-8")
            if force and path.exists():
                backups[path] = staging / "old"
                os.link(path, backups[path], follow_symlinks=False)
        written = []
        try:
            for path, source in staged.items():
                if path in backups:
                    source.replace(path)
                else:
                    os.link(source, path)
                written.append(path)
        except OSError:
            for path in reversed(written):
                if path in backups:
                    backups[path].replace(path)
                else:
                    path.unlink()
            raise


def scaffold_adapter(
    engine_name: str, modality: Modality | str, *, project_root: Path, dry_run: bool = True, force: bool = False,
) -> AdapterScaffold:
    if (
        not IDENTIFIER.fullmatch(engine_name) or keyword.iskeyword(engine_name)
        or engine_name in {"base", "registry"}
    ):
        raise ValueError("Engine name must be a non-reserved snake_case Python identifier")
    modality = Modality(modality)
    class_name = "".join(part.capitalize() for part in engine_name.split("_")) + "Adapter"
    root = project_root.resolve()
    files = {
        root / f"src/tarmac/adapters/{engine_name}.py": _adapter(engine_name, class_name, modality),
        root / f"tests/test_adapter_{engine_name}.py": _test(engine_name, class_name, modality),
    }
    catalog = dedent(f"""\
        - id: {engine_name}-local
          name: {engine_name}
          modality: {modality}
          engine: {engine_name}
          path: "/Volumes/ModelsSSD/Models/{engine_name}"
          est_ram_gb: 1.0
          tier: warm
          idle_ttl_sec: 120
          engine_config:
            base_url: "http://127.0.0.1:19190"
        """)
    registry = (
        f"    from tarmac.adapters.{engine_name} import {class_name}\n"
        f"    # Add to the adapter class tuple in build_default_adapters:\n"
        f"        {class_name},\n"
    )
    if not dry_run:
        _write(files, root, force=force)
    return AdapterScaffold(files, "".join("  " + line for line in catalog.splitlines(keepends=True)), registry)
