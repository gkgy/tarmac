#!/usr/bin/env python3
"""
Tarmac Concurrent Long-Context KV-Cache & Slot-Draining Stress Benchmark
------------------------------------------------------------------------
Standard-library-only reproducible benchmark for measuring:
  - a1            : 2 concurrent uncached long-context bursts on the primary model
  - a2            : N concurrent (--concurrency, default 4) uncached long-context bursts
  - a3            : N concurrent extended (~1.4x blocks) uncached bursts (safety-gated)
  - b             : Cross-exclusive contention (primary busy > drain_timeout_sec vs
                    contender model) + concurrent same-model probe (B3) and optional
                    unrelated ready-slot probe during SlotDraining
  - max_concurrent: Concurrent burst verifying per-model max_concurrent 200 vs 409
                    (with RFC 9110 Retry-After) behavior

Non-destructive: never modifies user config files or restarts daemons.
All targets are parameterized via CLI flags or environment variables.
"""

import argparse
import concurrent.futures
import http.client
import json
import os
import sys
import threading
import time
import urllib.parse


def parse_base_url(raw_url):
    parsed = urllib.parse.urlparse(raw_url)
    scheme = (parsed.scheme or "http").lower()
    if scheme not in ("http", "https"):
        raise ValueError(f"Unsupported URL scheme: {scheme!r}")
    host = parsed.hostname or "127.0.0.1"
    port = parsed.port or (443 if scheme == "https" else 80)
    prefix = parsed.path.rstrip("/")
    return scheme, host, port, prefix


def make_connection(endpoint, timeout=10.0):
    scheme, host, port, _ = endpoint
    if scheme == "https":
        return http.client.HTTPSConnection(host, port, timeout=timeout)
    return http.client.HTTPConnection(host, port, timeout=timeout)


def fetch_json(endpoint, path, timeout=5.0):
    _, _, _, prefix = endpoint
    conn = make_connection(endpoint, timeout=timeout)
    try:
        conn.request("GET", f"{prefix}{path}")
        resp = conn.getresponse()
        raw = resp.read()
        if resp.status != 200:
            return None
        return json.loads(raw.decode("utf-8"))
    except Exception:
        return None
    finally:
        conn.close()


def discover_first_model(endpoint):
    data = fetch_json(endpoint, "/v1/models", timeout=5.0)
    if not isinstance(data, dict):
        return ""
    items = data.get("data") or []
    for item in items:
        if isinstance(item, dict) and item.get("id"):
            return str(item["id"])
    return ""


def fetch_status(endpoint):
    d = fetch_json(endpoint, "/api/status", timeout=5.0)
    if not isinstance(d, dict):
        return None
    mem = d.get("memory") or {}
    sched = d.get("scheduler") or {}
    slots = sched.get("loaded_slots") or []
    return {
        "ts": round(time.time(), 3),
        "used_gb": round(float(mem.get("used_gb", 0)), 3),
        "available_gb": round(float(mem.get("available_gb", 0)), 3),
        "wired_gb": round(float(mem.get("wired_gb", 0)), 3),
        "swap_used_gb": round(float(mem.get("swap_used_gb", 0)), 3),
        "swap_total_gb": round(float(mem.get("swap_total_gb", 0)), 3),
        "pressure_level": mem.get("pressure_level"),
        "kernel_pressure_level": mem.get("kernel_pressure_level"),
        "allocated_gb": round(float(sched.get("allocated_gb", 0)), 3),
        "slots": [
            {
                "id": (s.get("model") or {}).get("id"),
                "state": s.get("state"),
                "allocated_gb": s.get("allocated_gb"),
                "active_requests": s.get("active_requests"),
            }
            for s in slots
        ],
    }


class StatusSampler:
    def __init__(self, endpoint, interval=0.5):
        self.endpoint = endpoint
        self.interval = interval
        self.samples = []
        self._stop = threading.Event()
        self._t0 = None
        self._thread = None
        self.aborted_safety = False

    def start(self):
        self.samples = []
        self._stop.clear()
        self._t0 = time.perf_counter()
        self._thread = threading.Thread(target=self._run, daemon=True)
        self._thread.start()

    def _run(self):
        while not self._stop.is_set():
            st = fetch_status(self.endpoint)
            if st is not None:
                st["t_rel"] = round(time.perf_counter() - self._t0, 2)
                self.samples.append(st)
                if (st.get("kernel_pressure_level") or 1) >= 4 or (st.get("available_gb") or 99) < 2.0:
                    self.aborted_safety = True
            self._stop.wait(self.interval)

    def stop(self):
        self._stop.set()
        if self._thread:
            self._thread.join(timeout=3)
        return self.summarize()

    def summarize(self):
        if not self.samples:
            return {}
        base = self.samples[0]
        end = self.samples[-1]
        return {
            "sample_count": len(self.samples),
            "safety_triggered": self.aborted_safety,
            "baseline": {
                "used_gb": base["used_gb"],
                "available_gb": base["available_gb"],
                "wired_gb": base["wired_gb"],
                "swap_used_gb": base["swap_used_gb"],
                "kernel_pressure_level": base["kernel_pressure_level"],
                "allocated_gb": base["allocated_gb"],
            },
            "peak": {
                "max_used_gb": max(s["used_gb"] for s in self.samples),
                "min_available_gb": min(s["available_gb"] for s in self.samples),
                "max_wired_gb": max(s["wired_gb"] for s in self.samples),
                "max_swap_used_gb": max(s["swap_used_gb"] for s in self.samples),
                "delta_swap_gb": round(max(s["swap_used_gb"] for s in self.samples) - base["swap_used_gb"], 3),
                "max_kernel_pressure_level": max((s["kernel_pressure_level"] or 0) for s in self.samples),
                "pressure_levels_seen": sorted(list({str(s["pressure_level"]) for s in self.samples})),
                "max_allocated_gb": max(s["allocated_gb"] for s in self.samples),
                "max_active_requests": max(
                    sum((sl.get("active_requests") or 0) for sl in s["slots"]) for s in self.samples
                ),
            },
            "post": {
                "used_gb": end["used_gb"],
                "available_gb": end["available_gb"],
                "wired_gb": end["wired_gb"],
                "swap_used_gb": end["swap_used_gb"],
                "kernel_pressure_level": end["kernel_pressure_level"],
                "allocated_gb": end["allocated_gb"],
            },
        }


def build_unique_long_prompt(req_tag, target_blocks):
    """
    Generate a unique ~target_blocks*60-token technical log with a unique salt at the beginning
    so prefix caching cannot collapse concurrent requests into a single shared KV block.
    """
    nonce = f"UNIQUE-NONCE-{req_tag}-{int(time.time() * 1000)}"
    lines = [f"[SESSION_HEADER {nonce}] Audit stream for isolated worker {req_tag}."]
    for i in range(max(1, target_blocks)):
        lines.append(
            f"Record {req_tag}-{i:04d} ({nonce[:18]}): Substation loop {(i % 17) + 1} reported "
            f"bus voltage {110.2 + (i % 23) * 0.41:.2f} kV, thermal delta {6.1 + (i % 19) * 0.33:.2f} C, "
            f"differential pressure {0.42 + (i % 11) * 0.07:.2f} MPa, harmonic THD {0.85 + (i % 9) * 0.12:.2f}%, "
            f"and bearing vibration {1.15 + (i % 13) * 0.14:.2f} mm/s across feeder bay {(i % 7) + 1}."
        )
    lines.append(
        f"\nMarker check for {req_tag}: Summarize in 5 concise numbered engineering bullets "
        f"(~200 words total) the main operational anomalies and monitoring thresholds shown in {nonce}."
    )
    return "\n".join(lines)


def send_stream_chat(
    endpoint,
    model,
    prompt,
    max_tokens=256,
    timeout=240.0,
    disable_thinking=True,
    req_id="r",
    stop_after_s=None,
):
    payload = {
        "model": model,
        "messages": [{"role": "user", "content": prompt}],
        "temperature": 0.0,
        "max_tokens": max_tokens,
        "stream": True,
        "stream_options": {"include_usage": True},
    }
    if disable_thinking:
        payload["chat_template_kwargs"] = {"enable_thinking": False}
    body = json.dumps(payload).encode("utf-8")

    _, _, _, prefix = endpoint
    t0 = time.perf_counter()
    conn = make_connection(endpoint, timeout=timeout)
    try:
        conn.request(
            "POST",
            f"{prefix}/v1/chat/completions",
            body=body,
            headers={
                "Content-Type": "application/json",
                "X-Tarmac-Source": f"kv-stress-{req_id}",
            },
        )
        resp = conn.getresponse()
        status = resp.status
        retry_after = resp.getheader("Retry-After")
        if status != 200:
            raw = resp.read().decode("utf-8", errors="replace")
            return {
                "req_id": req_id,
                "model": model,
                "http_status": status,
                "retry_after": retry_after,
                "elapsed_s": round(time.perf_counter() - t0, 3),
                "error_body": raw[:500],
            }

        ttft_s = None
        chunks = 0
        text_chars = 0
        usage = {}
        stopped_early = False

        while True:
            if stop_after_s and (time.perf_counter() - t0) >= stop_after_s:
                stopped_early = True
                break
            line = resp.readline()
            if not line:
                break
            s = line.decode("utf-8", errors="replace").strip()
            if not s.startswith("data:"):
                continue
            data_str = s[5:].strip()
            if data_str == "[DONE]":
                break
            try:
                ev = json.loads(data_str)
            except Exception:
                continue
            if ev.get("usage"):
                usage = ev["usage"]
            choices = ev.get("choices") or []
            if choices:
                delta = choices[0].get("delta") or {}
                piece = (delta.get("content") or "") + (delta.get("reasoning_content") or "")
                if piece:
                    if ttft_s is None:
                        ttft_s = time.perf_counter() - t0
                    chunks += 1
                    text_chars += len(piece)

        total_s = time.perf_counter() - t0
        comp_toks = usage.get("completion_tokens") or chunks
        gen_s = max(total_s - (ttft_s or 0.0), 0.001)
        p_details = usage.get("prompt_tokens_details") or {}
        return {
            "req_id": req_id,
            "model": model,
            "http_status": status,
            "retry_after": retry_after,
            "prompt_tokens": usage.get("prompt_tokens"),
            "cached_tokens": p_details.get("cached_tokens"),
            "completion_tokens": comp_toks,
            "chunks": chunks,
            "text_chars": text_chars,
            "ttft_s": round(ttft_s, 3) if ttft_s is not None else None,
            "total_s": round(total_s, 3),
            "decode_tps": round(comp_toks / gen_s, 2) if comp_toks else 0.0,
            "stopped_early": stopped_early,
        }
    except Exception as exc:
        return {
            "req_id": req_id,
            "model": model,
            "http_status": None,
            "retry_after": None,
            "elapsed_s": round(time.perf_counter() - t0, 3),
            "exception": f"{type(exc).__name__}: {exc}",
        }
    finally:
        conn.close()


def run_scenario_a(endpoint, model, label, concurrency, blocks, max_tokens, timeout_s, disable_thinking):
    print(
        f"\n=== Running {label} (model={model}, concurrency={concurrency}, blocks={blocks}, max_tokens={max_tokens}) ===",
        flush=True,
    )
    sampler = StatusSampler(endpoint, 0.5)
    sampler.start()
    time.sleep(0.5)
    t_wall0 = time.perf_counter()
    prompts = [build_unique_long_prompt(f"{label}-R{i + 1}", blocks) for i in range(concurrency)]
    results = []
    with concurrent.futures.ThreadPoolExecutor(max_workers=concurrency) as ex:
        futs = [
            ex.submit(
                send_stream_chat,
                endpoint,
                model,
                prompts[i],
                max_tokens,
                timeout_s,
                disable_thinking,
                f"{label}-R{i + 1}",
            )
            for i in range(concurrency)
        ]
        for f in concurrent.futures.as_completed(futs):
            results.append(f.result())
    wall_s = round(time.perf_counter() - t_wall0, 3)
    time.sleep(0.5)
    mem_summary = sampler.stop()
    results.sort(key=lambda r: r["req_id"])
    ok = [r for r in results if r.get("http_status") == 200]
    status_counts = {}
    for r in results:
        key = str(r.get("http_status"))
        status_counts[key] = status_counts.get(key, 0) + 1
    total_prompt = sum((r.get("prompt_tokens") or 0) for r in ok)
    total_comp = sum((r.get("completion_tokens") or 0) for r in ok)
    agg_tps = round(total_comp / max(wall_s, 0.001), 2)
    out = {
        "label": label,
        "model": model,
        "concurrency": concurrency,
        "blocks": blocks,
        "wall_s": wall_s,
        "succeeded": f"{len(ok)}/{concurrency}",
        "status_counts": status_counts,
        "total_prompt_tokens": total_prompt,
        "total_completion_tokens": total_comp,
        "aggregate_output_tps": agg_tps,
        "memory": mem_summary,
        "requests": results,
    }
    print(json.dumps(out, indent=2, ensure_ascii=False), flush=True)
    return out


def run_scenario_max_concurrent(endpoint, model, concurrency, blocks, max_tokens, timeout_s, disable_thinking):
    label = f"MAX_CONCURRENT_{concurrency}x"
    out = run_scenario_a(
        endpoint,
        model,
        label,
        concurrency=concurrency,
        blocks=min(blocks, 40),
        max_tokens=max_tokens,
        timeout_s=timeout_s,
        disable_thinking=disable_thinking,
    )
    retry_afters = sorted({r.get("retry_after") for r in out["requests"] if r.get("retry_after") is not None})
    out["retry_after_values"] = retry_afters
    return out


def run_scenario_b(
    endpoint,
    primary_model,
    contender_model,
    probe_model,
    blocks,
    drain_hold_sec,
    timeout_s,
    disable_thinking,
):
    if not contender_model:
        out = {
            "label": "Scenario_B_Cross_Exclusive_Contention",
            "skipped": True,
            "reason": "no --contender-model (or TARMAC_CONTENDER_MODEL) provided",
        }
        print(json.dumps(out, indent=2, ensure_ascii=False), flush=True)
        return out

    print(
        f"\n=== Running Scenario B: Cross-Exclusive Contention ({primary_model} vs {contender_model}, hold={drain_hold_sec}s) ===",
        flush=True,
    )
    sampler = StatusSampler(endpoint, 0.5)
    sampler.start()
    time.sleep(0.5)

    hold_blocks = min(blocks, 180)
    long_prompt = (
        build_unique_long_prompt("B1-HOLD", hold_blocks)
        + "\n\nNOW IGNORE THE 5-BULLET LIMIT ABOVE. Instead, write a comprehensive numbered technical manual "
        "with EXACTLY 400 distinct, detailed numbered entries (Entry 1 through Entry 400). "
        "Each entry must contain 3 full engineering sentences covering diagnostics, root cause, and mitigation. "
        "Do not abbreviate, do not skip numbers, and continue all the way to Entry 400."
    )
    b3_prompt = build_unique_long_prompt("B3-SAME-MODEL-PROBE", min(blocks, 30))

    b2_delay = min(3.0, max(0.2, drain_hold_sec * 0.15))
    b3_delay = min(10.0, max(b2_delay + 0.3, drain_hold_sec * 0.35))
    t0 = time.perf_counter()
    results = {}

    def run_b1():
        results["b1_primary"] = send_stream_chat(
            endpoint,
            primary_model,
            long_prompt,
            max_tokens=16384,
            timeout=max(timeout_s, drain_hold_sec + 30.0),
            disable_thinking=disable_thinking,
            req_id="B1-Primary",
            stop_after_s=drain_hold_sec,
        )

    def run_b2():
        time.sleep(b2_delay)
        launched = round(time.perf_counter() - t0, 2)
        res = send_stream_chat(
            endpoint,
            contender_model,
            "Reply with a single short sentence confirming readiness.",
            max_tokens=32,
            timeout=max(timeout_s, drain_hold_sec + 30.0),
            disable_thinking=disable_thinking,
            req_id="B2-Contender",
        )
        res["launched_at_s"] = launched
        results["b2_contender"] = res

    def run_b3():
        time.sleep(b3_delay)
        launched = round(time.perf_counter() - t0, 2)
        res = send_stream_chat(
            endpoint,
            primary_model,
            b3_prompt,
            max_tokens=64,
            timeout=max(timeout_s, drain_hold_sec + 30.0),
            disable_thinking=disable_thinking,
            req_id="B3-SameModel-During-Drain",
        )
        res["launched_at_s"] = launched
        results["b3_same_model_during_drain"] = res

    def run_b4():
        time.sleep(b3_delay)
        launched = round(time.perf_counter() - t0, 2)
        res = send_stream_chat(
            endpoint,
            probe_model,
            "Reply with OK.",
            max_tokens=16,
            timeout=30.0,
            disable_thinking=disable_thinking,
            req_id="B4-Unrelated-Slot-During-Drain",
        )
        res["launched_at_s"] = launched
        results["b4_unrelated_probe_during_drain"] = res

    fns = [run_b1, run_b2, run_b3]
    if probe_model:
        fns.append(run_b4)
    threads = [threading.Thread(target=fn) for fn in fns]
    for th in threads:
        th.start()
    for th in threads:
        th.join()

    time.sleep(0.5)
    mem_summary = sampler.stop()
    out = {
        "label": "Scenario_B_Cross_Exclusive_Contention",
        "primary_model": primary_model,
        "contender_model": contender_model,
        "probe_model": probe_model or None,
        "drain_hold_sec": drain_hold_sec,
        "memory": mem_summary,
        "results": results,
    }
    print(json.dumps(out, indent=2, ensure_ascii=False), flush=True)
    return out


def parse_scenarios(raw):
    valid = {"all", "a1", "a2", "a3", "b", "max_concurrent"}
    items = [s.strip().lower() for s in raw.split(",") if s.strip()]
    if not items:
        return ["a1", "a2", "a3", "b"]
    for item in items:
        if item not in valid:
            raise ValueError(f"Unknown scenario {item!r}; valid choices: {sorted(valid)}")
    if "all" in items:
        return ["a1", "a2", "a3", "b", "max_concurrent"]
    return items


def build_parser():
    p = argparse.ArgumentParser(
        description="Reproducible Tarmac concurrent KV-cache & SlotDraining stress benchmark."
    )
    p.add_argument(
        "--base-url",
        default=os.environ.get("TARMAC_BASE_URL", "http://127.0.0.1:19000"),
        help="Tarmac HTTP gateway base URL (env: TARMAC_BASE_URL, default: http://127.0.0.1:19000)",
    )
    p.add_argument(
        "--model",
        default=os.environ.get("TARMAC_PRIMARY_MODEL", ""),
        help="Primary model ID (env: TARMAC_PRIMARY_MODEL; defaults to first model from /v1/models)",
    )
    p.add_argument(
        "--contender-model",
        default=os.environ.get("TARMAC_CONTENDER_MODEL", ""),
        help="Optional exclusive contender model ID for Scenario B (env: TARMAC_CONTENDER_MODEL)",
    )
    p.add_argument(
        "--probe-model",
        default=os.environ.get("TARMAC_PROBE_MODEL", ""),
        help="Optional unrelated ready model ID probed during Scenario B SlotDraining (env: TARMAC_PROBE_MODEL)",
    )
    p.add_argument(
        "--scenarios",
        default="all",
        help="Comma-separated scenarios: all,a1,a2,a3,b,max_concurrent (default: all)",
    )
    p.add_argument(
        "--concurrency",
        type=int,
        default=4,
        help="Concurrency level for a2, a3, and max_concurrent scenarios (default: 4)",
    )
    p.add_argument(
        "--blocks",
        type=int,
        default=200,
        help="Unique synthetic log blocks per prompt (~60 tokens/block; default: 200)",
    )
    p.add_argument(
        "--max-tokens",
        type=int,
        default=256,
        help="max_tokens for Scenarios A and max_concurrent (default: 256)",
    )
    p.add_argument(
        "--drain-hold-sec",
        type=float,
        default=75.0,
        help="Max hold duration in seconds for Scenario B primary stream (default: 75.0)",
    )
    p.add_argument(
        "--timeout-sec",
        type=float,
        default=240.0,
        help="HTTP read timeout per request in seconds (default: 240.0)",
    )
    p.add_argument(
        "--no-disable-thinking",
        action="store_true",
        help="Do not inject chat_template_kwargs.enable_thinking=false",
    )
    p.add_argument(
        "--output",
        default="./kv_concurrency_results.json",
        help="Output JSON report path (default: ./kv_concurrency_results.json)",
    )
    return p


def main(argv=None):
    args = build_parser().parse_args(argv)
    if args.concurrency < 1:
        print("Error: --concurrency must be >= 1", file=sys.stderr)
        return 2
    if args.blocks < 1:
        print("Error: --blocks must be >= 1", file=sys.stderr)
        return 2

    try:
        endpoint = parse_base_url(args.base_url)
        scenarios = parse_scenarios(args.scenarios)
    except ValueError as exc:
        print(f"Error: {exc}", file=sys.stderr)
        return 2

    primary_model = args.model.strip()
    if not primary_model:
        primary_model = discover_first_model(endpoint)
    if not primary_model:
        print(
            f"Error: could not determine primary model (pass --model or ensure {args.base_url}/v1/models is reachable)",
            file=sys.stderr,
        )
        return 1

    disable_thinking = not args.no_disable_thinking
    report = {
        "timestamp": time.strftime("%Y-%m-%dT%H:%M:%S%z"),
        "base_url": args.base_url,
        "primary_model": primary_model,
        "contender_model": args.contender_model or None,
        "probe_model": args.probe_model or None,
        "scenarios_requested": scenarios,
        "initial_status": fetch_status(endpoint),
        "scenarios": {},
    }

    a2_result = None
    safety_aborted = False

    if "a1" in scenarios:
        a1 = run_scenario_a(
            endpoint,
            primary_model,
            "A1_2x",
            concurrency=2,
            blocks=args.blocks,
            max_tokens=args.max_tokens,
            timeout_s=args.timeout_sec,
            disable_thinking=disable_thinking,
        )
        report["scenarios"]["a1"] = a1
        if a1["memory"].get("safety_triggered"):
            safety_aborted = True
            print("SAFETY ABORT after a1!", flush=True)

    if "a2" in scenarios and not safety_aborted:
        a2_result = run_scenario_a(
            endpoint,
            primary_model,
            f"A2_{args.concurrency}x",
            concurrency=args.concurrency,
            blocks=args.blocks,
            max_tokens=args.max_tokens,
            timeout_s=args.timeout_sec,
            disable_thinking=disable_thinking,
        )
        report["scenarios"]["a2"] = a2_result
        if a2_result["memory"].get("safety_triggered"):
            safety_aborted = True

    if "a3" in scenarios and not safety_aborted:
        allow_a3 = True
        if a2_result is not None:
            a2_peak = a2_result["memory"].get("peak", {})
            allow_a3 = (
                (a2_peak.get("max_kernel_pressure_level") or 0) <= 2
                and (a2_peak.get("min_available_gb") or 99) >= 3.5
            )
        if allow_a3:
            a3_blocks = max(args.blocks + 1, int(args.blocks * 1.4))
            a3 = run_scenario_a(
                endpoint,
                primary_model,
                f"A3_{args.concurrency}x_ext",
                concurrency=args.concurrency,
                blocks=a3_blocks,
                max_tokens=args.max_tokens,
                timeout_s=args.timeout_sec,
                disable_thinking=disable_thinking,
            )
            report["scenarios"]["a3"] = a3
        else:
            report["scenarios"]["a3"] = {
                "label": f"A3_{args.concurrency}x_ext",
                "skipped": True,
                "reason": "safety gate triggered based on a2 memory headroom",
            }

    if "b" in scenarios:
        st = fetch_status(endpoint)
        if st is None or (st.get("kernel_pressure_level") or 1) < 4:
            report["scenarios"]["b"] = run_scenario_b(
                endpoint,
                primary_model,
                args.contender_model.strip(),
                args.probe_model.strip(),
                args.blocks,
                args.drain_hold_sec,
                args.timeout_sec,
                disable_thinking,
            )
        else:
            report["scenarios"]["b"] = {
                "label": "Scenario_B_Cross_Exclusive_Contention",
                "skipped": True,
                "reason": "kernel pressure level critical before starting Scenario B",
            }

    if "max_concurrent" in scenarios:
        report["scenarios"]["max_concurrent"] = run_scenario_max_concurrent(
            endpoint,
            primary_model,
            args.concurrency,
            args.blocks,
            args.max_tokens,
            args.timeout_sec,
            disable_thinking,
        )

    report["final_status"] = fetch_status(endpoint)
    out_dir = os.path.dirname(os.path.abspath(args.output))
    if out_dir:
        os.makedirs(out_dir, exist_ok=True)
    with open(args.output, "w", encoding="utf-8") as f:
        json.dump(report, f, indent=2, ensure_ascii=False)
    print(f"\nSAVED: {args.output}", flush=True)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
