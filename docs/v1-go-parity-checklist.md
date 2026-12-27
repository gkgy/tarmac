# Tarmac v1.0.0 Pure Go Backend Parity Checklist (`v0.7.7` -> `v1.0.0`)

> **Scope**: 100% functional parity with Tarmac `v0.7.7` (Python 3.12 + FastAPI + Uvicorn + Typer + FastMCP + SQLite) rewritten as a single `darwin/arm64` Pure Go binary (`CGO_ENABLED=0`), seamlessly retaining the native Swift desktop shell (`Tarmac.app`) while eliminating the embedded Python 3.12 runtime (~2,400+ files).

---

## 1. HTTP / SSE Gateway Routes (44 + 1 Endpoints)

### 1.1 Inference & Multi-Modal OpenAI-Compatible Endpoints
| # | Method & Path | v0.7.7 Behavior & Contract | Go Package | Status |
| --- | --- | --- | --- | --- |
| 1 | `GET /v1/models` | Lists non-`decision` models with `id`, `object`, `created`, `owned_by`, `provider`, `name`, `display_name`, optional `context_length` | `internal/gateway` | Implemented & Verified |
| 2 | `POST /v1/chat/completions` | Non-streaming & zero-buffer SSE streaming (`text/event-stream`, `X-Accel-Buffering: no`, `Cache-Control: no-store`); alias resolution; `auto_route` (`X-Tarmac-Routed-Model`, `X-Tarmac-Route-Reason`); stale Orca/Pi 1-token budget recovery; `ToolLoopGuard` (`X-Tarmac-Tool-Loop-Guard: nudge\|break`); live `StreamMeter` tok/s tap | `internal/gateway` | Implemented & Verified |
| 3 | `POST /v1/responses` | OpenAI Responses API compatibility wrapper onto `/v1/chat/completions` scheduling pipeline (`v0.7.7` had no native route; added in `v1.0.0` for Responses clients) | `internal/gateway` | Implemented & Verified |
| 4 | `POST /v1/systemone` | Cooperative `Laya-MLX` proxy (`http://` loopback / RFC1918 / `169.254/16` / `*.local`), loopback `launchctl kickstart` recovery, 8 MiB bound, no LLM eviction, `X-Tarmac-Duration-Ms` / `X-Tarmac-Source` / passthrough headers | `internal/gateway` | Implemented & Verified |
| 5 | `POST /v1/systemone/batch` | Batch System-One decision proxy with same host validation & activity summary | `internal/gateway` | Implemented & Verified |
| 6 | `POST /v1/images/generations` | Image generation (`h3metal` / `comfyui`), returns `created` + image records | `internal/gateway` | Implemented & Verified |
| 7 | `POST /v1/videos/generations` | Async `202` queued `JobRecord` by default; `async_mode: false` synchronous invoke | `internal/gateway` | Implemented & Verified |
| 8 | `POST /v1/audio/transcriptions` | Multipart (`file`, 25 MiB cap) or JSON (`path` / `audio_base64`) ASR invoke | `internal/gateway` | Implemented & Verified |
| 9 | `POST /v1/audio/speech` | TTS invoke returning WAV bytes with `X-Tarmac-Output-Path` & `X-Legion-Output-Path` | `internal/gateway` | Implemented & Verified |
| 10 | `POST /v1/ocr` | Multipart (`file`, 25 MiB cap) or JSON (`path` / `image_base64`, optional `prompt`) OCR invoke | `internal/gateway` | Implemented & Verified |

### 1.2 Control Plane, Observability, Onboarding, Naming & Engines
| # | Method & Path | v0.7.7 Behavior & Contract | Go Package | Status |
| --- | --- | --- | --- | --- |
| 11 | `GET /health` | `{"status":"ok"}` + `X-Tarmac-Pid` header | `internal/gateway` | Implemented & Verified |
| 12 | `GET /api/status` | `version`, `current_tasks`, `memory`, `volume`, `memory_breakdown`, `scheduler` (no `engine_config`), `queued_jobs_count`, `background_ocr`, `background`, `external_services`, `unmanaged_processes`, `external_coordination`, `external_launchctl_stop` | `internal/gateway` | Implemented & Verified |
| 13 | `GET /api/models` | Catalog list (optional `?modality=`), excluding `engine_config`, adding `loaded` & `over_budget` | `internal/gateway` | Implemented & Verified |
| 14 | `POST /api/models/{model_id}/load` | Acquires lease (rejects virtual `auto_route`) -> `{"model_id","state":"ready"}` | `internal/gateway` | Implemented & Verified |
| 15 | `POST /api/models/{model_id}/unload` | Evicts slot -> `{"model_id","unloaded":bool}` | `internal/gateway` | Implemented & Verified |
| 16 | `POST /api/invoke` | Generic model invoke (returns WAV response if `audio` bytes present) | `internal/gateway` | Implemented & Verified |
| 17 | `POST /api/jobs` | Enqueue job (`201 Created`) with foreground reservation & worker wake | `internal/gateway` | Implemented & Verified |
| 18 | `GET /api/jobs` | List jobs (`?status=`, `?limit=50`, 1..1000) | `internal/gateway` | Implemented & Verified |
| 19 | `GET /api/jobs/{job_id}` | Fetch job record or `404` | `internal/gateway` | Implemented & Verified |
| 20 | `GET /api/activity` | Active/queued/recent (90s, max 12), `idle` model IDs, `last_generation` | `internal/gateway` | Implemented & Verified |
| 21 | `GET /api/events` | 2s SSE `event: status` stream (redacted volume message, model ID only, sanitized job summary) | `internal/gateway` | Implemented & Verified |
| 22 | `GET /api/incidents` | `recent`, `bursts` (60s anchored windows), `groups`, `actions` (`?limit=50`, 1..500) | `internal/gateway` | Implemented & Verified |
| 23 | `POST /api/memory/evict-all` | Evict non-micro (or `?include_micro=true`) -> `{"evicted":[...]}` | `internal/gateway` | Implemented & Verified |
| 24 | `POST /api/memory/reclaim-external` | Same-origin loopback + `external_coordination` + `confirm:true` (+ optional `allow_stop`) | `internal/gateway` | Implemented & Verified |
| 25 | `GET /api/model-recommendations` | `total_gb`, `pressure`, per-model working context & defaults | `internal/gateway` | Implemented & Verified |
| 26 | `GET /api/naming` | Same-origin loopback dry-run preview of published display names & synced clients | `internal/gateway` | Implemented & Verified |
| 27 | `POST /api/naming` | Preview / apply / sync / rollback 5 badge styles × 3 verbosity levels + custom aliases | `internal/gateway` | Implemented & Verified |
| 28 | `GET /api/connect` | Pi MCP & model provider registration status (`Cache-Control: no-store`) | `internal/gateway` | Implemented & Verified |
| 29 | `GET /api/onboard/info` | Sources, detected clients, tools, `mcp_connections`, `branding_style`, previews, `welcome`, `memory` | `internal/gateway` | Implemented & Verified |
| 30 | `POST /api/onboard/scan` | 6-source model discovery (`ollama`, `lmstudio`, `huggingface`, `gguf`, `splash`, `strata`) | `internal/gateway` | Implemented & Verified |
| 31 | `POST /api/onboard/apply` | Incremental `merge` or `replace` onboarding with dry-run & active-slot protection | `internal/gateway` | Implemented & Verified |
| 32 | `POST /api/onboard/branding` | Legacy branding style alias delegating to `/api/naming` | `internal/gateway` | Implemented & Verified |
| 33 | `POST /api/onboard/clear` | Evict non-micro slots + soft-release verified cooperative Splash weights | `internal/gateway` | Implemented & Verified |
| 34 | `POST /api/onboard/connect` | Preview or apply MCP & Skill config for `pi`, `claude`, `codex`, `cursor`, `opencode`, `generic`, `harness` | `internal/gateway` | Implemented & Verified |
| 35 | `POST /api/onboard/policy` | Update per-model `policy` or global `soft_budget_gb` / `hard_budget_gb` | `internal/gateway` | Implemented & Verified |
| 36 | `GET /api/engines/doctor` | 10-engine health, storage isolation, models, tips, legacy warnings, `client_sync` | `internal/gateway` | Implemented & Verified |
| 37 | `GET /api/engines/upgrades` | Upgrade plans for one engine or all 10 engines (`?engine=`, `?check_remote=`) | `internal/gateway` | Implemented & Verified |
| 38 | `POST /api/engines/upgrades/apply` | Dry-run or same-origin loopback apply with engine maintenance drain & rollback | `internal/gateway` | Implemented & Verified |
| 39 | `GET /api/engines/upgrades/history` | Recent 30 upgrade records (`Cache-Control: no-store`) | `internal/gateway` | Implemented & Verified |
| 40 | `GET /api/outputs/file` | Range-capable media preview under `outputs_root` (`nosniff`, `no-store`, `..` & SSD checks) | `internal/gateway` | Implemented & Verified |
| 41 | `POST /api/outputs/reveal` | Same-origin loopback Finder reveal under `outputs_root` | `internal/gateway` | Implemented & Verified |
| 42 | `POST /api/prefill` | Prefix-Only speculative KV prefill with all 5 safety guards & preemption | `internal/gateway` | Implemented & Verified |
| 43 | `GET /api/splash/idle` | Attached Splash Local idle policy status | `internal/gateway` | Implemented & Verified |
| 44 | `POST /api/splash/idle` | Update Splash Local idle minutes (1..1440, 409 `Retry-After: 5` on busy) or unload managed Splash | `internal/gateway` | Implemented & Verified |
| 45 | `POST /api/background-{kind}` | Background `ocr` / `text` admission with foreground epoch/grace/GPU checks & preemption | `internal/gateway` | Implemented & Verified |
| 46 | `GET /` & `GET /dashboard` | Embedded `//go:embed` WebUI with exact SHA-256 CSP hashes & `X-Content-Type-Options: nosniff` | `internal/webui` | Implemented & Verified |

### 1.3 Error Semantics & RFC 9110 `Retry-After`
- `404`: `ModelNotFoundError`
- `400`: `ContextLengthExceeded` (`error.type="invalid_request_error"`, `error.code="context_length_exceeded"`)
- `507`: Upstream 507 preserved (`error.upstream_status=507`)
- `503`: `AdapterUnavailableError`, `VolumeUnavailableError`, `MemoryBudgetError` (with `blockers` top-5 & `guidance`)
- `409` Retryable (with decimal integer `Retry-After`, clamped to `60`s):
  - `ModelBusyError`, `AdapterBusyError`, Splash idle lock busy -> default `Retry-After: 5`
  - `DrainTimeoutError` -> default `Retry-After: 15`
  - Applies identically to streaming pre-handshake errors
- `409` Non-retryable (NO `Retry-After`): upgrade failure/refusal, onboard/policy/naming conflicts
- `502`: `AdapterOperationError`

---

## 2. Stdio MCP Server (All 18 Tools)

JSON-RPC 2.0 over stdio (`initialize`, `notifications/initialized`, `tools/list`, `tools/call`, `ping`):
1. `tarmac_status`
2. `tarmac_list_models`
3. `tarmac_scan_models`
4. `tarmac_onboard_models`
5. `tarmac_set_model_policy`
6. `tarmac_manage_runway`
7. `tarmac_configure_naming`
8. `tarmac_connect_agent`
9. `tarmac_doctor`
10. `tarmac_upgrade_plan`
11. `tarmac_chat`
12. `tarmac_generate_image`
13. `tarmac_transcribe`
14. `tarmac_speak`
15. `tarmac_generate_video`
16. `tarmac_ocr`
17. `tarmac_job_status`
18. `tarmac_evict_memory`

Supports gateway mode (`TARMAC_BASE_URL`, default `http://127.0.0.1:19000`) and `--direct` in-process mode (with isolated `-mcp` SQLite DB).

---

## 3. CLI Subcommands & Multi-Entrypoint Dispatch

Single `arm64` binary `tarmac` dispatches via `argv[0]` / `TARMAC_ENTRYPOINT`:
- `tarmacd` / `legiond`: runs HTTP gateway server with bounded graceful shutdown (`3s`)
- `tarmac-mcp` / `legion-mcp`: runs stdio MCP server
- `tarmac` / `legion`: full CLI with `--version` (`1.0.0`), global/command `--json`:
  - `up [--host] [--port] [--mock]`
  - `open [--no-browser] [--wait-sec 15]`
  - `stop`
  - `status [--url] [--json]`
  - `models [--json]`
  - `run MODEL [PROMPT] [--payload '{}'] [--direct] [--url] [--path] [--prompt]`
  - `evict [--model ID | --all] [--url] [--json]`
  - `prefill --model ID (--file PATH | --text TEXT) [--url] [--ttl 60] [--source] [--timeout 30] [--json]`
  - `scan [--write-report PATH] [--dry-run] [--source ...] [--extra-path ...] [--json]`
  - `onboard [--source ...] [--extra-path ...] [--id ...] [--mode merge|replace] [--dry-run] [--json]`
  - `naming [--badge-style] [--verbosity] [--model-id] [--custom-alias] [--sync] [--apply] [--rollback] [--json]`
  - `policy [--model-id] [--policy] [--soft-budget-gb] [--hard-budget-gb] [--json]`
  - `connect [TARGET] [--apply] [--yes] [--json]`
  - `doctor [--check-remote] [--json]`
  - `verify-config [--catalog] [--pi-models] [--require-registered] [--include-discovered] [--check-engine-configs/--no-check-engine-configs] [--json]`
  - `upgrade [ENGINE] [--check-remote] [--apply] [--yes]`
  - `migrate [--write-guide PATH]`
  - `scaffold adapter ENGINE --modality MODALITY [--write] [--force]`
  - `snapshot capture [-o PATH] [--catalog] [--pi-models] [--app-path] [--json]`
  - `snapshot compare BEFORE [--after] [--catalog] [--pi-models] [--app-path] [--strict-signature] [--json]`
  - `skill --export DIR`
  - `install-launcher [--dry-run] [--force]`
  - `uninstall-launcher`
  - `mcp [--direct]`

---

## 4. Core Subsystems & Engine Adapters

- **Memory Probe & Scheduler**: `sysctl hw.memsize`, `vm_stat`, `sysctl vm.swapusage`, `sysctl kern.memorystatus_vm_pressure_level`, `lsof`/`ps`/`top` process tree footprint & external service probe, `soft/hard/micro` budgets, `exclusive/warm/micro` eviction, foreground preemption & `foreground_grace_sec`, idle TTL reaper, `VolumeGuard`, cooperative whitelist, `managed-slots.json` PGID orphan sweep.
- **AutoRouter (`auto_route`)**: `0ms` `tools_target`, Laya-MLX `/v1/systemone` choice classifier, sticky debounce, deterministic fallback, circular/modality validation.
- **ToolLoopGuard**: Non-mutating two-tier breaker (`streak==2` nudge, `streak>=3` strips `tools`/`tool_choice`/`parallel_tool_calls` + break).
- **Speculative Prefill (`/api/prefill`)**: All 5 guards (loaded READY only, idle only, SHA-256 prefix TTL dedup, forced `max_tokens=1`/`stream=false` without polluting `last_generation`, immediate preemption on foreground/background/unload).
- **Engine Adapters (12 + Mock)**: `llama_cpp` (per-model `server_bin` validation, draft/mmproj/extra_args hygiene), `splash` (attached & managed + 1.8.0 prefix cache & kv_format/ple/expert/sparse_kv/extra_args validation), `omlx`, `strata`, `h3metal`, `comfyui` (isolated `--database-url sqlite:///:memory:` & `--user-directory`), `h3capp` (Bearer token from file, never logged), `ollama`, `lmstudio`, `faster_whisper`, `qwen3_tts`, `ocr` (external configured `python_executable` invoked via inline `-c` script; zero Python bundled in `Tarmac.app`), `mock`.
- **SQLite Store**: Pure Go `modernc.org/sqlite`, WAL mode, schema-compatible `jobs`, `inference_incidents`, `inference_actions` tables.
- **Swift Desktop Shell & DMG**: Native Swift `Tarmac.app` preserved, Python 3.12 runtime removed, `Contents/Resources/bin/tarmac` Go `arm64` binary + updated `bootstrap.sh`, `CFBundleShortVersionString = 1.0.0`, `MITNC-1.0` license, 20-pattern zero-leak verification.
