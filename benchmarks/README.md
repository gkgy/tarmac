# Tarmac KV-Cache & Concurrency Benchmarks

可复现的并发长上下文 KV-Cache 与排空争用压测脚本，仅依赖 Python 3 标准库（零第三方依赖），不改动任何本地配置文件或守护进程状态。

Reproducible concurrent long-context KV-cache and slot-draining stress benchmark using only the Python 3 standard library (no third-party dependencies, non-destructive).

## Quick Start / 快速开始

```bash
# Auto-discover first model from /v1/models and run A1/A2/A3 + max_concurrent
python3 benchmarks/kv_concurrency_stress.py \
  --base-url http://127.0.0.1:19000 \
  --scenarios a1,a2,max_concurrent

# Full suite including Scenario B (cross-exclusive contention + unrelated ready-slot probe)
python3 benchmarks/kv_concurrency_stress.py \
  --base-url http://127.0.0.1:19000 \
  --model my-primary-llm \
  --contender-model my-second-exclusive-llm \
  --probe-model my-micro-or-coop-model \
  --scenarios all \
  --output ./kv_concurrency_results.json
```

## Scenarios / 压测场景

| Scenario | 说明 / Description |
| --- | --- |
| `a1` | 2 路并发唯一前缀长上下文（默认 200 blocks ≈ 12K tokens/路），阻止前缀缓存复用以测试真实 KV 内存开销。 |
| `a2` | `--concurrency` 路并发唯一前缀长上下文（默认 4 路 × 200 blocks）。 |
| `a3` | `--concurrency` 路并发扩展长上下文（`1.4 × blocks`），自动受 `a2` 内存余量与内核压力门控保护。 |
| `b` | 跨独占模型争用：主模型长流持续超过排空超时，期间并发触发独占争用者（B2）、同模型探针（B3）及可选无关就绪槽位探针（B4），实测 `SlotDraining` 期间队头无阻塞与 `409 Retry-After` 行为。需提供 `--contender-model`。 |
| `max_concurrent` | 对 `--model` 突发 `--concurrency` 路并发请求，汇总 `HTTP 200` / `HTTP 409` / `HTTP 503` 计数及 `Retry-After` 响应头，验证单模型 `max_concurrent` 护栏。 |
| `all` | 顺序执行 `a1,a2,a3,b,max_concurrent`。 |

## Parameters & Environment Variables / 参数与环境变量

| CLI Flag | Env Var | Default | Description |
| --- | --- | --- | --- |
| `--base-url` | `TARMAC_BASE_URL` | `http://127.0.0.1:19000` | Tarmac HTTP 网关地址 |
| `--model` | `TARMAC_PRIMARY_MODEL` | *(auto from `/v1/models`)* | 主测模型 ID |
| `--contender-model` | `TARMAC_CONTENDER_MODEL` | *(optional)* | 场景 B 的独占争用模型 ID |
| `--probe-model` | `TARMAC_PROBE_MODEL` | *(optional)* | 场景 B 排空期间并发探测的无关已就绪槽位 ID |
| `--scenarios` | — | `all` | 逗号分隔的场景列表：`all,a1,a2,a3,b,max_concurrent` |
| `--concurrency` | — | `4` | `a2` / `a3` / `max_concurrent` 的并发路数 |
| `--blocks` | — | `200` | 每路唯一合成日志块数（约 60 tokens/block） |
| `--max-tokens` | — | `256` | 场景 A 与 `max_concurrent` 的单路最大输出 token |
| `--drain-hold-sec` | — | `75.0` | 场景 B 主请求最长流式保持秒数 |
| `--timeout-sec` | — | `240.0` | 单次 HTTP 请求超时秒数 |
| `--no-disable-thinking` | — | `false` | 保留模型默认 thinking 行为，不注入 `enable_thinking: false` |
| `--output` | — | `./kv_concurrency_results.json` | 结果 JSON 输出路径 |
