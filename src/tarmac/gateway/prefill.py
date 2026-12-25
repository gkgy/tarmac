"""Zero-intrusion Prefix-Only speculative prefill endpoint (POST /api/prefill)."""

import hashlib
import json
import re
from typing import Any

from fastapi import FastAPI, HTTPException
from fastapi.responses import JSONResponse
from pydantic import BaseModel, ConfigDict, Field

from tarmac.core.activity import metadata
from tarmac.core.jobs import JobQueue
from tarmac.core.scheduler import (
    MemoryLeaseScheduler,
    PrefillOutcome,
    prepare_prefill_payload,
    request_source,
)
from tarmac.models import InvokeRequest, Modality, ModelSpec

_SOURCE_RE = re.compile(r"[A-Za-z0-9._-]{1,48}")
_DEFAULT_SOURCE = "speculative-prefill"
_NON_PREFIX_KEYS = frozenset({
    "model",
    "messages",
    "ttl_sec",
    "source",
    "max_tokens",
    "max_completion_tokens",
    "stream",
    "stream_options",
    "n",
    "stop",
    "seed",
    "temperature",
    "top_p",
    "top_k",
    "min_p",
    "presence_penalty",
    "frequency_penalty",
    "repetition_penalty",
    "logit_bias",
    "logprobs",
    "top_logprobs",
    "user",
})


class PrefillRequest(BaseModel):
    model_config = ConfigDict(extra="allow")

    model: str = Field(min_length=1)
    messages: list[dict[str, Any]] = Field(min_length=1)
    ttl_sec: float = Field(default=60.0, ge=0, le=86400, allow_inf_nan=False)
    source: str | None = Field(default=None)


def prefix_hash(
    model_id: str,
    messages: list[dict[str, Any]],
    *,
    extra: dict[str, Any] | None = None,
) -> str:
    """Return a deterministic SHA-256 digest for (model_id, canonical_json(messages), template_extra)."""
    canonical = json.dumps(messages, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    material = f"{model_id}\0{canonical}"
    if extra:
        filtered = {k: v for k, v in extra.items() if k not in _NON_PREFIX_KEYS and v is not None}
        if filtered:
            canonical_extra = json.dumps(filtered, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
            material = f"{material}\0{canonical_extra}"
    return hashlib.sha256(material.encode("utf-8")).hexdigest()


def _resolve_source(raw: str | None, existing_meta: dict[str, Any] | None) -> str:
    if isinstance(raw, str) and _SOURCE_RE.fullmatch(raw):
        return raw
    if isinstance(existing_meta, dict):
        header_source = existing_meta.get("source")
        if isinstance(header_source, str) and header_source != "unknown" and _SOURCE_RE.fullmatch(header_source):
            return header_source
    return _DEFAULT_SOURCE


def install_prefill(
    app: FastAPI,
    scheduler: MemoryLeaseScheduler,
    jobs: JobQueue,
    chat_aliases: dict[str, ModelSpec],
) -> None:
    @app.post("/api/prefill")
    async def prefill(request: PrefillRequest) -> JSONResponse:
        alias_model = chat_aliases.get(request.model)
        model = alias_model or scheduler.get_model(request.model)
        if model.engine == "auto_route":
            raise HTTPException(
                400, f"Virtual auto_route model {model.id} is only supported by /v1/chat/completions",
            )
        if model.modality not in {Modality.LLM, Modality.VLM}:
            raise HTTPException(400, f"Model {model.id} does not support speculative prefill")

        fast_skip = scheduler.prefill_skip_reason(model.id)
        if fast_skip is not None:
            return JSONResponse(
                PrefillOutcome(status="skipped", reason=fast_skip, model_id=model.id).to_response(),
                status_code=202,
            )

        if await jobs.has_outstanding(model.id):
            return JSONResponse(
                PrefillOutcome(status="skipped", reason="slot_busy", model_id=model.id).to_response(),
                status_code=202,
            )

        raw_payload = request.model_dump(exclude={"model", "ttl_sec", "source"}, exclude_none=True)
        payload = prepare_prefill_payload(model, raw_payload)
        digest = prefix_hash(model.id, request.messages, extra=payload)

        existing_meta = metadata.get()
        source = _resolve_source(request.source, existing_meta)
        info = dict(existing_meta or {})
        info["source"] = source
        info["operation"] = "KV 预热"
        meta_token = metadata.set(info)
        source_token = request_source.set(source)
        try:
            call = InvokeRequest(
                model_id=model.id,
                payload=payload,
                chat_alias=request.model if alias_model and request.model != model.id else None,
            )
            outcome = await scheduler.speculative_prefill(
                call,
                prefix_digest=digest,
                ttl_sec=request.ttl_sec,
                source=source,
            )
        finally:
            request_source.reset(source_token)
            metadata.reset(meta_token)

        status_code = 200 if outcome.status == "warmed" else 202
        return JSONResponse(outcome.to_response(), status_code=status_code)
