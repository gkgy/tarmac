"""Gateway-level two-tier tool-loop circuit breaker for /v1/chat/completions."""

from __future__ import annotations

import json
from typing import Any

TOOL_LOOP_HEADER = "X-Tarmac-Tool-Loop-Guard"

_NUDGE_NOTICE = (
    "\n\n[Tarmac Tool-Loop Guard]: You have called the exact same tool with identical arguments "
    "2 times in a row. Do NOT repeat this call again; inspect the error/output above, "
    "try a different path/command, or answer the user directly."
)


def _break_notice(streak: int) -> str:
    return (
        f"\n\n[Tarmac Tool-Loop Guard]: You have called the exact same tool with identical arguments "
        f"{streak} times in a row. Do NOT repeat this call again; tools are disabled for this turn. "
        "Inspect the error/output above and answer the user directly in plain text."
    )


def _canonical_arguments(raw_args: Any) -> str:
    if raw_args is None:
        return ""
    if isinstance(raw_args, str):
        try:
            parsed = json.loads(raw_args)
        except ValueError:
            return raw_args.strip()
        return json.dumps(parsed, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    if isinstance(raw_args, (dict, list, int, float, bool)):
        return json.dumps(raw_args, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    return str(raw_args).strip()


def _tool_calls_signature(tool_calls: Any) -> tuple[tuple[str, str], ...] | None:
    if not isinstance(tool_calls, list) or not tool_calls:
        return None
    items: list[tuple[str, str]] = []
    for call in tool_calls:
        if not isinstance(call, dict):
            return None
        func = call.get("function")
        if isinstance(func, dict):
            name = func.get("name")
            raw_args = func.get("arguments")
        else:
            name = call.get("name")
            raw_args = call.get("arguments")
        if not isinstance(name, str) or not name.strip():
            return None
        items.append((name.strip(), _canonical_arguments(raw_args)))
    return tuple(items)


def _detect_trailing_loop_streak(messages: list[Any]) -> tuple[int, int | None]:
    """Count trailing consecutive identical (assistant.tool_calls -> tool+) turns."""
    idx = len(messages) - 1
    last_tool_idx: int | None = None
    target_sig: tuple[tuple[str, str], ...] | None = None
    streak = 0

    while idx >= 0:
        tool_end = idx
        while idx >= 0 and isinstance(messages[idx], dict) and messages[idx].get("role") == "tool":
            idx -= 1
        if idx == tool_end:
            break
        if last_tool_idx is None:
            last_tool_idx = tool_end

        if idx < 0 or not isinstance(messages[idx], dict) or messages[idx].get("role") != "assistant":
            break
        sig = _tool_calls_signature(messages[idx].get("tool_calls"))
        if sig is None:
            break

        if target_sig is None:
            target_sig = sig
            streak = 1
        elif sig == target_sig:
            streak += 1
        else:
            break
        idx -= 1

    return streak, last_tool_idx


def _append_notice_to_content(content: Any, notice: str) -> Any:
    """Append guard notice to a tool message's content without mutating caller objects."""
    if content is None:
        return notice.lstrip("\n")
    if isinstance(content, str):
        return content + notice
    if isinstance(content, list):
        parts = list(content)
        if parts:
            tail = parts[-1]
            if isinstance(tail, dict) and tail.get("type") == "text" and isinstance(tail.get("text"), str):
                parts[-1] = {**tail, "text": tail["text"] + notice}
                return parts
            if isinstance(tail, str):
                parts[-1] = tail + notice
                return parts
        parts.append({"type": "text", "text": notice.lstrip("\n")})
        return parts
    return f"{content}{notice}"


def apply_tool_loop_guard(
    payload: dict[str, Any],
    *,
    enabled: bool = True,
) -> tuple[dict[str, Any], dict[str, str]]:
    """Inspect a chat completion payload and apply two-tier loop protection when needed.

    Never mutates caller-supplied ``payload`` or ``messages`` in place.
    """
    if not enabled:
        return payload, {}
    tools = payload.get("tools")
    if not isinstance(tools, list) or not tools:
        return payload, {}
    tool_choice = payload.get("tool_choice")
    if isinstance(tool_choice, str) and tool_choice.strip().casefold() == "none":
        return payload, {}
    messages = payload.get("messages")
    if not isinstance(messages, list) or not messages:
        return payload, {}

    streak, last_tool_idx = _detect_trailing_loop_streak(messages)
    if streak < 2 or last_tool_idx is None:
        return payload, {}

    notice = _NUDGE_NOTICE if streak == 2 else _break_notice(streak)
    new_messages = list(messages)
    last_tool_msg = dict(new_messages[last_tool_idx])
    last_tool_msg["content"] = _append_notice_to_content(last_tool_msg.get("content"), notice)
    new_messages[last_tool_idx] = last_tool_msg

    guarded = dict(payload)
    guarded["messages"] = new_messages

    if streak >= 3:
        # Remove tool definitions and tool_choice so every OpenAI-compatible backend
        # (llama.cpp with or without --jinja, Splash, oMLX, Strata) must emit plain text.
        guarded.pop("tools", None)
        guarded.pop("tool_choice", None)
        guarded.pop("parallel_tool_calls", None)
        return guarded, {TOOL_LOOP_HEADER: "break"}

    return guarded, {TOOL_LOOP_HEADER: "nudge"}
