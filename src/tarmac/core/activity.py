"""Request-scoped, payload-free view of work admitted by this gateway."""
import asyncio
import json
import logging
import math
import re
import time
import unicodedata
from collections import deque
from collections.abc import Callable
from contextlib import contextmanager
from contextvars import ContextVar
from datetime import UTC, datetime
from pathlib import Path
from urllib.parse import unquote
from uuid import uuid4

from fastapi import Request

logger = logging.getLogger(__name__)
metadata = ContextVar("tarmac_activity_metadata", default=None)
SOURCES = {"tarmac-console", "background-worker", "tarmac-cli", "tarmac-mcp", "tarmac-desktop",
           "orca-pi", "pi", "pi-fast-jev", "deepseek-harness", "speculative-prefill"}
OPERATIONS = {"llm": "对话生成", "vlm": "对话生成", "image": "图像生成", "video": "视频生成",
              "asr": "语音转写", "tts": "语音合成", "ocr": "文档 OCR", "decision": "上下文瘦身"}
TOKEN_SPEED_MODALITIES = frozenset({"llm", "vlm"})
_MAX_SSE_LINE_BYTES = 2 * 1024 * 1024
_LIVE_MIN_ELAPSED_SEC = 0.25
_LIVE_MIN_DELTAS = 2
_CALIBRATE_MIN_DECODE_SEC = 0.05
_CALIBRATE_MIN_WALL_SEC = 0.01
_SLIDING_WINDOW_SEC = 2.5


def _finite_float(value: object, *, positive: bool = False) -> float | None:
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return None
    val = float(value)
    if not math.isfinite(val):
        return None
    return val if (val > 0 if positive else val >= 0) else None


def _nonneg_int(value: object) -> int | None:
    if isinstance(value, bool) or not isinstance(value, int):
        return None
    return value if value >= 0 else None


def _has_output_delta(obj: dict) -> bool:
    choices = obj.get("choices")
    if not isinstance(choices, list) or not choices:
        return False
    first = choices[0]
    if not isinstance(first, dict):
        return False
    delta = first.get("delta")
    if not isinstance(delta, dict) or not delta:
        return False
    for key in ("content", "reasoning_content", "reasoning"):
        text = delta.get(key)
        if isinstance(text, str) and text:
            return True
    tool_calls = delta.get("tool_calls")
    if isinstance(tool_calls, list):
        for item in tool_calls:
            if not isinstance(item, dict):
                continue
            fn = item.get("function")
            if isinstance(fn, dict):
                args = fn.get("arguments")
                if isinstance(args, str) and args:
                    return True
    return False


class StreamMeter:
    """Zero-intrusion passive tap for LLM/VLM streaming and non-streaming token speed."""

    def __init__(
        self,
        *,
        streaming: bool,
        clock: Callable[[], float] = time.perf_counter,
        window_sec: float = _SLIDING_WINDOW_SEC,
    ):
        self.streaming = streaming
        self.clock = clock
        self.window_sec = window_sec
        self._started_at: float | None = None
        self._first_token_at: float | None = None
        self._delta_count: int = 0
        self._samples: deque[tuple[float, int]] = deque()
        self._buf = bytearray()
        self._discard_line = False
        self._timings_tps: float | None = None
        self._timings_predicted_n: int | None = None
        self._timings_predicted_ms: float | None = None
        self._timings_prompt_ms: float | None = None
        self._usage_tps: float | None = None
        self._usage_completion_tokens: int | None = None
        self._usage_ttft_ms: float | None = None
        self._completed = False
        self._aborted = False
        self._final_snapshot: dict | None = None

    @property
    def started(self) -> bool:
        return self._started_at is not None

    @property
    def completed(self) -> bool:
        return self._completed

    @property
    def aborted(self) -> bool:
        return self._aborted

    def start(self) -> None:
        if self._started_at is None:
            self._started_at = self.clock()

    def mark_completed(self) -> None:
        self._completed = True

    def abort(self) -> None:
        self._aborted = True

    def feed_bytes(self, chunk: bytes) -> None:
        if not chunk or self._aborted:
            return
        if self._started_at is None:
            self._started_at = self.clock()
        start = 0
        while True:
            nl = chunk.find(b"\n", start)
            if nl == -1:
                tail = chunk[start:]
                if not self._discard_line:
                    if len(self._buf) + len(tail) > _MAX_SSE_LINE_BYTES:
                        self._buf.clear()
                        self._discard_line = True
                    else:
                        self._buf.extend(tail)
                return
            segment = chunk[start:nl]
            start = nl + 1
            if self._discard_line:
                self._discard_line = False
                continue
            if self._buf:
                if len(self._buf) + len(segment) > _MAX_SSE_LINE_BYTES:
                    self._buf.clear()
                    continue
                self._buf.extend(segment)
                line = bytes(self._buf)
                self._buf.clear()
            else:
                if len(segment) > _MAX_SSE_LINE_BYTES:
                    continue
                line = segment
            self._consume_line(line)

    def _consume_line(self, raw_line: bytes) -> None:
        line = raw_line.strip()
        if not line.startswith(b"data:"):
            return
        payload = line[5:].lstrip()
        if not payload.startswith(b"{"):
            return
        try:
            obj = json.loads(payload)
        except (UnicodeDecodeError, ValueError):
            return
        if isinstance(obj, dict):
            self._observe_json(obj, is_stream_chunk=True)

    def _observe_json(self, obj: dict, *, is_stream_chunk: bool) -> None:
        timings = obj.get("timings")
        if isinstance(timings, dict):
            if (tps := _finite_float(timings.get("predicted_per_second"), positive=True)) is not None:
                self._timings_tps = tps
            if (pred_n := _nonneg_int(timings.get("predicted_n"))) is not None:
                self._timings_predicted_n = pred_n
            if (pred_ms := _finite_float(timings.get("predicted_ms"), positive=True)) is not None:
                self._timings_predicted_ms = pred_ms
            if (prompt_ms := _finite_float(timings.get("prompt_ms"))) is not None:
                self._timings_prompt_ms = prompt_ms

        usage = obj.get("usage")
        if isinstance(usage, dict):
            if (ct := _nonneg_int(usage.get("completion_tokens"))) is not None:
                self._usage_completion_tokens = ct
            if (gen_tps := _finite_float(usage.get("generation_tokens_per_second"), positive=True)) is not None:
                self._usage_tps = gen_tps
            elif (
                self._usage_tps is None
                and self._usage_completion_tokens
                and (gen_dur := _finite_float(usage.get("generation_duration"), positive=True)) is not None
            ):
                self._usage_tps = self._usage_completion_tokens / gen_dur
            if (ttft_s := _finite_float(usage.get("time_to_first_token"))) is not None:
                self._usage_ttft_ms = ttft_s * 1000.0

        if is_stream_chunk and _has_output_delta(obj):
            now = self.clock()
            self._delta_count += 1
            if self._first_token_at is None:
                self._first_token_at = now
                self._samples.append((now, 0))
            else:
                self._samples.append((now, self._delta_count - 1))
                self._prune_samples(now)

    def observe_response(self, data: dict) -> None:
        if self._started_at is None:
            self._started_at = self.clock()
        self._observe_json(data, is_stream_chunk=False)
        self._completed = True

    def _prune_samples(self, now: float) -> None:
        cutoff = now - self.window_sec
        while len(self._samples) > 2 and self._samples[1][0] <= cutoff:
            self._samples.popleft()

    def _ttft_ms(self) -> float | None:
        if self._first_token_at is not None and self._started_at is not None:
            return round(max(0.0, (self._first_token_at - self._started_at) * 1000.0), 1)
        if self._timings_prompt_ms is not None:
            return round(self._timings_prompt_ms, 1)
        if self._usage_ttft_ms is not None:
            return round(self._usage_ttft_ms, 1)
        return None

    def _fallback_span(self, count: int, end_ts: float) -> float | None:
        if self._first_token_at is not None and count >= _LIVE_MIN_DELTAS:
            decode_span = end_ts - self._first_token_at
            if decode_span >= _CALIBRATE_MIN_DECODE_SEC:
                return decode_span
        if self._started_at is not None:
            wall_span = end_ts - self._started_at
            if wall_span >= _CALIBRATE_MIN_WALL_SEC:
                return wall_span
        return None

    def _calibrated(self, end_ts: float) -> tuple[float | None, int, bool]:
        if self._timings_tps is not None:
            tokens = (
                self._usage_completion_tokens
                or self._timings_predicted_n
                or self._delta_count
            )
            return round(self._timings_tps, 1), tokens, False

        if self._usage_tps is not None:
            tokens = self._usage_completion_tokens or self._delta_count
            return round(self._usage_tps, 1), tokens, False

        if self._timings_predicted_n and self._timings_predicted_ms:
            rate = self._timings_predicted_n * 1000.0 / self._timings_predicted_ms
            if math.isfinite(rate) and rate > 0:
                return round(rate, 1), self._timings_predicted_n, False

        if self._usage_completion_tokens is not None and self._usage_completion_tokens > 0:
            span = self._fallback_span(self._usage_completion_tokens, end_ts)
            if span is not None:
                return round(self._usage_completion_tokens / span, 1), self._usage_completion_tokens, False
            return None, self._usage_completion_tokens, False

        if self.streaming and self._delta_count > 0 and self._first_token_at is not None:
            span = self._fallback_span(self._delta_count, end_ts)
            if span is not None:
                return round(self._delta_count / span, 1), self._delta_count, True
            return None, self._delta_count, True

        tokens = self._usage_completion_tokens or self._timings_predicted_n or self._delta_count
        return None, tokens, self.streaming

    def snapshot(self) -> dict:
        if self._final_snapshot is not None:
            return self._final_snapshot.copy()
        now = self.clock()
        elapsed_ms = (
            round(max(0.0, (now - self._started_at) * 1000.0), 1)
            if self._started_at is not None
            else 0.0
        )
        if not self.streaming:
            return {
                "phase": "generating",
                "streaming": False,
                "elapsed_ms": elapsed_ms,
                "tok_per_sec": None,
                "output_tokens": 0,
                "ttft_ms": None,
                "estimated": False,
            }
        if self._first_token_at is None:
            return {
                "phase": "prefill",
                "streaming": True,
                "elapsed_ms": elapsed_ms,
                "tok_per_sec": None,
                "output_tokens": 0,
                "ttft_ms": None,
                "estimated": True,
            }
        tok_per_sec: float | None = None
        estimated = True
        output_tokens = (
            self._usage_completion_tokens
            or self._timings_predicted_n
            or self._delta_count
        )
        if self._timings_tps is not None:
            tok_per_sec = round(self._timings_tps, 1)
            estimated = False
        elif self._usage_tps is not None:
            tok_per_sec = round(self._usage_tps, 1)
            estimated = False
        elif (
            now - self._first_token_at >= _LIVE_MIN_ELAPSED_SEC
            and self._delta_count >= _LIVE_MIN_DELTAS
            and len(self._samples) >= 2
        ):
            self._prune_samples(now)
            base_ts, base_count = self._samples[0]
            _, last_count = self._samples[-1]
            span = now - base_ts
            window_tokens = last_count - base_count
            if span > 0 and window_tokens > 0:
                tok_per_sec = round(window_tokens / span, 1)
        return {
            "phase": "generating",
            "streaming": True,
            "elapsed_ms": elapsed_ms,
            "tok_per_sec": tok_per_sec,
            "output_tokens": output_tokens,
            "ttft_ms": self._ttft_ms(),
            "estimated": estimated,
        }

    def finish(self, *, ok: bool = True) -> dict:
        if self._final_snapshot is not None:
            return self._final_snapshot.copy()
        if self._buf and not self._discard_line:
            self._consume_line(bytes(self._buf))
            self._buf.clear()
        end_ts = self.clock()
        duration_ms = (
            round(max(0.0, (end_ts - self._started_at) * 1000.0), 1)
            if self._started_at is not None
            else 0.0
        )
        if ok and not self._aborted:
            tok_per_sec, output_tokens, estimated = self._calibrated(end_ts)
        else:
            tok_per_sec = None
            output_tokens = self._usage_completion_tokens or self._timings_predicted_n or self._delta_count
            estimated = self.streaming
        phase = "ended" if ok and not self._aborted else "interrupted"
        self._final_snapshot = {
            "phase": phase,
            "streaming": self.streaming,
            "elapsed_ms": duration_ms,
            "duration_ms": duration_ms,
            "tok_per_sec": tok_per_sec,
            "output_tokens": output_tokens,
            "ttft_ms": self._ttft_ms(),
            "estimated": estimated,
        }
        return self._final_snapshot.copy()


def label(raw):
    if not isinstance(raw, str) or len(raw) > 1024:
        return ""
    value = unquote(raw)
    if any(unicodedata.category(c).startswith("C") for c in value):
        return ""
    return value.strip()[:80]


async def identify_activity(http: Request):
    headers = http.headers
    source = headers.get("x-tarmac-source")
    if http.url.path in {"/v1/systemone", "/v1/systemone/batch"}:
        if not (isinstance(source, str) and re.fullmatch(r"[A-Za-z0-9._-]{1,48}", source)):
            source = "pi-fast-jev"
    elif source not in SOURCES:
        ua = headers.get("user-agent", "").lower()
        source = next((s for s in ("deepseek-harness", "pi") if ua.startswith(s + "/")), "unknown")
    session = headers.get("x-tarmac-session", "")
    if not re.fullmatch(r"[A-Za-z0-9_.:-]{1,96}", session):
        session = ""
    operation = {
        "/api/background-ocr": "后台 OCR",
        "/api/background-text": "后台文本",
        "/api/prefill": "KV 预热",
        "/v1/systemone": "上下文瘦身",
        "/v1/systemone/batch": "上下文瘦身",
    }.get(http.url.path)
    if source == "deepseek-harness" and headers.get("x-tarmac-purpose") == "session-title":
        operation = "生成会话标题"
    metadata.set({"source": source, "session": session,
                  "workspace": label(headers.get("x-tarmac-workspace")),
                  "title": label(headers.get("x-tarmac-title")), "operation": operation})


def describe(modality, payload):
    info = dict(metadata.get() or {})
    operation = info.get("operation") or OPERATIONS.get(modality, "模型推理")
    messages = payload.get("messages")
    if operation == "对话生成" and isinstance(messages, list) and messages:
        last = messages[-1]
        if isinstance(last, dict) and last.get("role") in {"tool", "function"}:
            operation = "工具续答"
    if modality in {"ocr", "asr"} and not info.get("title"):
        filename = payload.get("path") or payload.get("filename")
        if isinstance(filename, str):
            info["title"] = label(Path(filename).name)
    return {"source": "unknown", "title": "", "session": "", "workspace": "", **info, "operation": operation}


class ActivityBoard:
    def __init__(
        self,
        *,
        clock: Callable[[], float] = time.perf_counter,
        mono_clock: Callable[[], float] = time.monotonic,
    ):
        self.active: dict[str, dict] = {}
        self.recent = deque(maxlen=12)
        self._meters: dict[str, StreamMeter] = {}
        self.last_generation: dict | None = None
        self._clock = clock
        self._mono_clock = mono_clock

    def start_meter(self, key: str) -> StreamMeter | None:
        meter = self._meters.get(key)
        if meter is not None:
            meter.start()
        return meter

    @contextmanager
    def track(self, model, payload, *, streaming: bool = False, record_generation: bool = True):
        info = describe(model.modality, payload)
        key = info.get("job_id") or uuid4().hex
        modality = str(model.modality)
        started = self._clock()
        row = {**info, "id": key, "model_id": model.id, "model_name": model.name,
               "modality": modality, "state": "waiting", "started_at": datetime.now(UTC).isoformat()}
        self.active[key] = row
        meter = (
            StreamMeter(streaming=streaming, clock=self._clock)
            if record_generation and modality in TOKEN_SPEED_MODALITIES
            else None
        )
        if meter is not None:
            self._meters[key] = meter
        logger.info("activity start request=%s model=%s source=%s", key, model.id, row["source"])
        try:
            yield row
        except asyncio.CancelledError:
            row["state"] = "interrupted"
            raise
        except Exception:
            row["state"] = "failed"
            raise
        finally:
            self.active.pop(key, None)
            meter = self._meters.pop(key, None)
            if row["state"] in {"waiting", "running"}:
                row["state"] = "ended"
            row["duration_ms"] = round((self._clock() - started) * 1000.0, 2)
            if meter is not None:
                ok = row["state"] == "ended" and (not meter.streaming or meter.completed) and not meter.aborted
                final_metrics = meter.finish(ok=ok)
                row["metrics"] = final_metrics
                tps = final_metrics.get("tok_per_sec")
                tokens = final_metrics.get("output_tokens") or 0
                if ok and tps is not None and tps > 0 and tokens > 0:
                    self.last_generation = {
                        "model_id": model.id,
                        "model_name": model.name,
                        "tok_per_sec": tps,
                        "output_tokens": tokens,
                        "ttft_ms": final_metrics.get("ttft_ms"),
                        "duration_ms": row["duration_ms"],
                        "estimated": bool(final_metrics.get("estimated", False)),
                        "finished_at": datetime.now(UTC).isoformat(),
                    }
            logger.info("activity end request=%s model=%s state=%s duration_ms=%.2f",
                        key, model.id, row["state"], row["duration_ms"])
            self.recent.appendleft((self._mono_clock(), row))

    def snapshot(self, queued):
        now = self._mono_clock()
        finished = [row.copy() for stamp, row in self.recent if now - stamp < 90]
        active_rows = []
        for key, row in self.active.items():
            item = row.copy()
            meter = self._meters.get(key)
            if meter is not None and meter.started:
                item["metrics"] = meter.snapshot()
            active_rows.append(item)
        known = self.active.keys() | {row["id"] for row in finished}
        return {
            "active": active_rows + [r for r in queued if r["id"] not in known],
            "recent": finished,
            "last_generation": self.last_generation.copy() if self.last_generation else None,
        }
