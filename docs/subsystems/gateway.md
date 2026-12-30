# Subsystem: Unified HTTP Gateway, CLI & Job Worker

## 1. 职责边界
- **负责什么**：提供单入口 HTTP API（`127.0.0.1:19000`，OpenAI 兼容、视频、OCR 和控制面 `/api/*`）、后台异步 Job 消费与进度更新，以及 `tarmac` CLI 和 `tarmac-mcp`。
- **不负责什么**：不在路由层写底层引擎启动细节或内存驱逐算法。

## 2. 关键入口文件
- `src/tarmac/gateway/app.py` — FastAPI 网关与生命周期管理
- `src/tarmac/core/auto_router.py` — 基于 Laya-MLX System-One 的网关虚拟自动路由（`engine: auto_route`，含 `tools_target` 工具感知直通）
- `src/tarmac/core/tool_guard.py` — 网关层两级工具防死循环断路器（`X-Tarmac-Tool-Loop-Guard: nudge|break`）
- `src/tarmac/gateway/prefill.py` — 零侵入 Prefix-Only 推测预热（`POST /api/prefill`）
- `src/tarmac/gateway/dashboard.py`、`src/tarmac/gateway/static/dashboard.html` — 本地 Runway 页面和 SSE
- `src/tarmac/cli.py` — Typer + Rich CLI
- `src/tarmac/core/launcher.py` — 用户级 macOS 启动器和守护进程管理
- `src/tarmac/mcp/server.py` — MCP stdio 入口和网关客户端
- `src/tarmac/registry/migrate.py` — 只读 LaunchAgent 规划与 Markdown 导出
- `src/tarmac/registry/connect.py` — Pi 接入状态、客户端配置预览和备份后注册
- `src/tarmac/registry/consistency.py` — 客户端同步漂移校验、更新前后配置快照与 `.app` 签名门禁
- `src/tarmac/core/worker.py` — 网关生命周期管理的后台队列消费者
- `tests/test_gateway.py`

## 3. 不变量与常见陷阱（Invariants）
1. **同步与异步调用**：`POST /v1/videos/generations` 默认返回 202 和任务记录，设置 `async_mode: false` 可等待生成结果。尺寸支持 H3cApp 预设（如 `smallSquare`）和应用允许的 `宽x高`。生图可由 `POST /api/jobs` 提交。通过 `GET /api/jobs/{id}` 查询 `phase`、`progress`、`error` 和 `result`，媒体结果包含文件路径。
2. **上传大小限制**：`POST /v1/ocr` 接受 JSON 的 `model`、`path` 或 `image_base64`、可选 `prompt`，也接受 multipart 的 `model`、`file`、可选 `prompt`。图片和音频的上传上限均为 25 MiB，服务端在读取请求体时检查大小。
3. **错误语义清晰**：缺失模型返回 `404`，未配置引擎/内存不足/外盘未挂载返回 `503`，槽位忙碌或 Drain 超时返回 `409`，底层引擎调用失败返回 `502`。可重试的瞬态 `409` 响应按 RFC 9110 附带非负整数秒 `Retry-After` 头（`ModelBusyError` / `AdapterBusyError` 及 Splash 忙碌锁默认 `5` 秒，包括目标槽位处于 `SlotDraining` 排空中、或触发模型级可选 `max_concurrent` / `kv_headroom_gb` 护栏快返场景；`DrainTimeoutError` 默认 `15` 秒，支持异常实例 `retry_after` 覆盖并上限钳位至 `60` 秒）；升级失败/拒绝与目录策略前置冲突等不可重试 `409` 不附带 `Retry-After`。单模型可选护栏 `max_concurrent`（`>= 1`）与 `kv_headroom_gb`（`> 0`，`ActiveRequests >= 1` 并发请求触发，`pressure=critical` 返 `503`、`available_gb < kv_headroom_gb` 返 `409 Retry-After: 5`）支持 `models.yaml` 顶层声明或 `engine_config` 回退声明（顶层优先，省略时 100% 向后兼容）。
4. **CLI 实机调用**：`tarmac up` 默认注册真实引擎，`tarmac up --mock` 提供模拟版本。`tarmac run MODEL [PROMPT] --payload 'JSON'` 使用运行中的网关 `/api/invoke`，加 `--direct` 则在当前进程使用本地租约并在结束后驱逐。ASR 和 OCR 的位置参数为输入路径，OCR 也支持 `--path` 和 `--prompt`。
5. **MCP**：`tarmac-mcp` 通过 stdio 提供 12 个工具，以 `TARMAC_BASE_URL` 调用运行中的网关，默认 `http://127.0.0.1:19000`。`--direct` 在同一进程运行调度器、队列和 worker，默认队列为 `data/tarmac-mcp.db`。每个进程独立管理租约，集中调度时让 MCP 客户端共用同一个网关。新增的 `tarmac_doctor` 和 `tarmac_upgrade_plan` 均为只读操作。
6. **迁移兼容性**：旧命令 `legion`、`legiond`、`legion-mcp` 暂时保留。音频响应使用 `X-Tarmac-Output-Path`，并同时提供 `X-Legion-Output-Path`。
7. **只读迁移**：`tarmac migrate` 从用户 LaunchAgents 读取配置、对照目录并标出当场核对的端口与驻留风险。`--write-guide` 可导出单独的 Markdown 报告。备份、停用和回滚命令仅供负责人批准后手动执行。
8. **Runway Dashboard**：`GET /` 和 `GET /dashboard` 提供可离线运行的同源 HTML 页面。内存和 SSD 卡片、模型载入、任务列表及试飞面板共用本地网关。`GET /api/events` 每两秒发出 `event: status`，内容为内存、SSD、租约与最近 50 个任务的公开摘要。连接断开即停止推送。事件排除引擎配置、任务原始参数及引擎原始错误。
9. **引擎控制面**：`GET /api/engines/doctor?check_remote=false` 返回诊断结果，旧后台服务按迁移目标合并并去重。`GET /api/engines/upgrades?engine=ENGINE&check_remote=false` 返回 `plans`，省略 `engine` 可查看十个引擎。计划中的 `availability` 可标记 `check_remote`、`current` 或 `unavailable`。`POST /api/engines/upgrades/apply` 接受 `{"engine":"ENGINE","dry_run":true}`，默认 dry-run。显式传入 `false` 仅允许回环同源请求。远端安装包策略需要 `?check_remote=true`。已执行的升级失败返回 HTTP 409，包含 `detail` 与 `outcome`（`failed`、`rolled_back` 或 `rollback_failed`）。`GET /api/engines/upgrades/history` 返回 `{"records":[...]}`，按最新写入顺序返回最多 30 条记录，包含前后版本、结果、时间和回滚命令，响应禁止缓存。建议保留默认回环监听。
10. **输出预览与 Finder**：`GET /api/outputs/file?path=...` 提供 PNG、JPEG、WebP、MP4、MOV、WAV、MP3 和 M4A 文件，支持 Range 请求，响应带 `nosniff` 与 `no-store`。`POST /api/outputs/reveal` 接受 `{"path":"绝对路径"}`，在 Finder 中选中文件或打开目录。传 `{}`、`null` 路径或空字符串打开现有输出根目录。Finder 请求要求回环同源，跨站请求返回 `403`。两个端点都要求 SSD 健康（否则 `503`），拒绝含 `..` 或解析后越过输出根目录的路径（`403`），目标不存在时返回 `404`。

11. **Chat Completions 流式透传**。`POST /v1/chat/completions` 设置 `stream: true` 时返回 `text/event-stream`，逐帧传递上游增量、工具调用及 `[DONE]`。握手失败返回 JSON 502。响应头发出后若上游中途异常中断或未发 `[DONE]` 且客户端上下文仍存活，网关先闭合未结束的行边界再补发一条脱敏后的 OpenAI 格式 SSE 错误帧（`data: {"error":{"code":"upstream_stream_error","message":...,"type":"server_error"}}\n\n`，且不补发 `[DONE]`）；客户端主动取消或正常 `[DONE]` 流零改动。普通 JSON 请求仍传递 `tools`，并保留上游 `choices` 中的 `tool_calls`。
12. **外部服务与接入状态**。`GET /api/status` 和 SSE `event: status` 的 `external_services` 只列出正在监听且未纳入活跃槽位的服务。字段包括端口、驻留状态、有限的公开模型 ID 和是否需要认证。Dashboard 的外部服务提示与 Pi 接入状态支持简体中文和英文。`GET /api/connect` 只返回 Pi 两项注册状态和默认 API 地址、MCP 命令。
13. **Laya-MLX System-One 决策代理**。`POST /v1/systemone`（及 `POST /v1/systemone/batch`）免代理转发至本机或局域网协同服务 `Laya-MLX`（默认 `http://127.0.0.1:18088`，支持 `http://` 下回环、RFC1918 私网、`169.254/16` 与 `*.local`，拒绝公网与非 `http` 协议；仅回环地址在端口未监听时尝试一次 `launchctl kickstart` 并轮询 `/health`，仍不可达返回 `503`）。调用不驱逐已加载的聊天大模型，在 `GET /api/activity` 中以默认来源 `pi-fast-jev`（或 `X-Tarmac-Source`）与耗时 `duration_ms` 记录无正文摘要。`modality: decision` 模型仅展示于 `/api/models`，不混入 OpenAI 聊天列表 `GET /v1/models`。
14. **Prefix-Only 推测预热（`POST /api/prefill`）**。用于在空闲窗口提前预热已载入 LLM/VLM 的 KV 缓存，接受 `{"model", "messages", "ttl_sec": 60, "source": "speculative-prefill"}`，支持模型 ID 或别名，严格遵守 5 条安全守卫：(1) **仅预热已就绪槽位**：模型未加载或非 `READY` 时直接返回 `202 {"status":"skipped","reason":"model_not_loaded"}`，绝不触发冷加载或驱逐；(2) **仅空闲执行**：槽位有活动/排队请求、任意活跃租约/后台推理、前台准入或维护中时返回 `202 {"status":"skipped","reason":"slot_busy"}`；(3) **前缀去重 TTL**：先补齐非预算 `request_defaults`（如 `chat_template_kwargs`、`reasoning_effort`），再对 `(model_id, canonical_json(messages), template_extra)` 计算 SHA-256，在 `ttl_sec`（0–86400s）内命中返回 `202 {"status":"skipped","reason":"already_warm"}`，模型卸载时自动清空该模型缓存；(4) **强制单 Token 且不污染测速**：始终强制 `max_tokens=1`、`stream=false`，不写入 `ActivityBoard.last_generation`；(5) **即时抢占取消**：按模型追踪在途预热任务，前台准入、`_acquire` 租约获取或卸载/驱逐到达时立即全局取消在途预热并关闭上游 `httpx` 连接后再服务真实请求，被抢占方返回 `202 {"status":"preempted","reason":"interactive_request"|"background_request"|"slot_unloading"}` 且不记错误日志或故障记录。配套 CLI `tarmac prefill --model <id> --file <path> | --text '...' [--url ...] [--ttl 60]` 便于本机或 Mac mini 零额外依赖触发。
15. **虚拟自动路由模型（`engine: auto_route`）与工具防死循环断路器**。在 `models.yaml` 中声明 `targets`、`default_target`、可选 `tools_target`、`classifier_model`（复用 `laya-mlx-systemone` 的本机或局域网 `base_url`）、`switch_min_confidence` 与 `classifier_timeout_s`。`/v1/chat/completions` 收到虚拟模型请求后，若 payload 含非空 `tools` 列表且 `tool_choice != "none"` 且配置了 `tools_target`，直接 0ms 路由至 `tools_target` 并返回 `X-Tarmac-Routed-Model: <tools_target>` 与 `X-Tarmac-Route-Reason: tools:agent`；否则提取最后一条 user 文本（兼容纯文本与多模态 `list`）经 `POST /v1/systemone` 的 `choice` 题型决策（失败降级至确定性规则，低置信度粘滞防抖）。在转发给后端前，若 `tarmac.yaml` 开启 `tool_loop_guard`（默认 `true`）且请求携带非空 `tools` 与 `tool_choice != "none"`，断路器倒序统计末尾连续相同规范签名 `(name, canonical_json_args)` 的 `assistant.tool_calls -> tool+` 轮次数 `streak`：`streak < 2` 零修改直通；`streak == 2` 在转发副本最后一条 `tool` 消息末尾追加纠偏提示并返回 `X-Tarmac-Tool-Loop-Guard: nudge`；`streak >= 3` 追加熔断提示并移除转发副本的 `tools`/`tool_choice`/`parallel_tool_calls` 强制输出纯文本，返回 `X-Tarmac-Tool-Loop-Guard: break`（绝不原地修改调用方对象）。流式与非流式均完整透传响应头并保留 `ActivityBoard.last_generation` tok/s 统计。`doctor` 统一校验 `targets`、`default_target` 与 `tools_target` 存在性、非虚拟环路及聊天模态，不误报缺少二进制。
16. **远程局域网 `llama_cpp` 槽位（`base_url` + WoL + SSH 启停）**。`llama_cpp` 模型配置 `engine_config.base_url`（与 `SystemOne` 共享同一套 RFC1918/回环/`169.254/16`/`*.local` 校验）时自动进入远程模式，支持 `tier: cooperative` 与 `est_ram_gb: 0`，复用 `/v1/chat/completions` 流式/非流式、ToolLoopGuard、`tarmac connect pi|harness`、`tarmac verify-config` 与 `tarmac evict --model <id>`；`doctor` 不要求本机存在 `model.Path` GGUF 文件，改为校验远程配置合法性。详细字段见 `docs/subsystems/adapters.md`。

## 启动器与控制台上手

- `tarmac install-launcher [--dry-run] [--force]` 安装 `/Applications/Tarmac.app` 和 `~/.local/bin/{tarmac,tarmacd,tarmac-mcp}`。Finder 双击、Spotlight 搜索和手动拖入 Dock 均使用同一个应用。`tarmac uninstall-launcher` 依据应用的 Bundle ID 和脚本的 Tarmac 标记移除文件。
- 默认配置根目录依次来自 `TARMAC_HOME`、包含 Tarmac 或 Legion 配置的当前目录、源码仓库。默认加载的数据库相对路径以该根目录为基准。安装的脚本会为三个命令指定安装时的项目路径。
- `tarmac open [--no-browser] [--wait-sec 15]` 复用健康的网关，否则在独立会话启动 `tarmacd`。`/health` 的 `X-Tarmac-Pid` 用于确认新进程就绪。托管状态保存在 `~/Library/Application Support/Tarmac/daemon.json`。日志优先写入健康的外接 SSD 输出目录，备用路径是 `~/Library/Logs/Tarmac/tarmacd.log`。外接 SSD 未挂载时，控制台仍可打开，外接盘卡片会提示连接。
- `tarmac stop` 校验记录的进程命令和启动时间，向同一网关请求释放模型，再发送 SIGTERM。通过 `tarmac up` 或其他方式启动的实例由其启动方管理。
- 控制台首次显示「30 秒上手 Tarmac」。关闭后仅在当前浏览器记录偏好，顶部「使用指南」始终可打开。顶部语言按钮可在简体中文和英文之间切换，默认中文。偏好保存在当前浏览器，切换时会立即翻译页面和已读取的诊断，无需重新请求诊断。OpenAI 地址随当前页面地址变化，另有 MCP 与启动命令的复制按钮。页面只运行由 CSP 哈希许可的本地脚本和样式。
- 跑道灯随内存压力变色。跑道上的飞机根据 SSE 槽位显示机型、预留内存和运行状态，可直接退回机库。引擎诊断折叠旧服务说明和升级记录。可安全应用的引擎提供「一键升级」及行内确认，确认后显示排空和升级状态，刷新诊断并显示结果与回滚命令。

- `tarmac connect [pi|codex|opencode|generic]` 默认只预览，省略目标时显示全部示例。Pi 和 OpenCode 可接入 Chat Completions，Codex 通过 MCP 接入。Pi 的显式应用使用 `tarmac connect pi --apply [--yes]`，只更新 `providers.tarmac` 和 `mcpServers.tarmac`，并在用户目录的 `Library/Application Support/Tarmac/connect-backups/` 下保存原文件。应用后可用 `pi mcp list` 验证注册，CLI 会输出逐文件回滚命令。

## 4. 专项验证命令
- 单元测试：`UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run pytest -v tests/test_gateway.py tests/test_dashboard.py tests/test_mcp.py`
- 烟雾测试：`UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run tarmac status && UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run tarmac models`
- MCP：以 stdio 客户端初始化连接，列出工具并调用 `tarmac_status` 和 `tarmac_list_models`。分别验证网关模式和 `--direct`。

## 5. 外部占用与协同释放

`GET /api/status` 与 SSE 返回 `external_services`、`unmanaged_processes` 和 `memory_breakdown`。控制台红色横幅列出端口冲突的进程与 PID。内存条先标出已测量的外部进程树 footprint，再将剩余已用内存分为槽位预留估算与系统其他占用。wired 仅作为独立指标显示，分段合计不超过系统已用内存。

`external_coordination: true` 开启同源回环的 `POST /api/memory/reclaim-external`。请求必须提交 JSON `{"confirm":true}`。执行前刷新归属，跳过占用冲突、托管或已附接的端口。Splash 请求释放权重，oMLX 仅卸载已确认驻留的模型，ComfyUI 调用 /free，H3cApp 可取消正在生成的任务。应答含逐操作状态与操作前后的内存快照，差值是系统观测值。

只有同时设置 `external_launchctl_stop: true` 并在确认请求中传入 `"allow_stop":true` 才允许回退。当前登记的任务为 `local.splash.qwen-uncensored`。软卸载接口返回 404、405 或 501 后，再校验 launchctl 报告的 PID 与监听者一致，随后请求 stop。拒绝、超时和忙碌状态均返回操作结果。

### Splash Local 空闲策略

首页的 Splash Local 卡片读取已登记的 8000 服务的原生权重状态。设置 1–1440 分钟后，已接入的空闲服务会重启并校验原生 `--idle-release` 参数。推理或维护占锁时返回 409。模型卸载后服务继续监听，直连、Magpie 和 Orca 共用同一实例。Tarmac 退出后，Splash 仍按同一策略卸载。

安装到现有 Splash Local 桌面启动脚本时，将本仓库的 `src/tarmac/core/splash_policy.py` 放在 `~/.local/share/splash-qwen/`，在原有模型、别名和服务参数准备完成后用 `from server import server; import splash_policy; splash_policy.serve(server, sys.argv)` 启动。策略文件位于 `~/Library/Application Support/Splash Local/tarmac-idle.json`，首次默认 10 分钟。

## 推理故障记录

`GET /api/incidents?limit=50` 返回最近的故障、按模型和失败阶段汇总的次数，以及调度器实际采取的释放和重新准入操作。数据保存在本机 Tarmac SQLite 数据库。数据库仅记录故障元数据、上游状态码及系统内存快照。入口位于控制台的「引擎诊断 → 推理故障记录」。聊天和流式请求保留上游的 507；客户端可在收到任何响应正文前识别该错误。队列中的模型任务亦使用同一套记录机制。

聊天模型在 `GET /v1/models` 的 `context_length` 公布目录中配置的上下文大小。接入方应给回复预留 token。收到 HTTP 400、`error.code=context_length_exceeded` 时，应保留用户目标和关键工具结果，压缩历史后再试。故障时间与模型可在 `/api/incidents` 按 `ContextLengthExceeded` 查找。

「模型设置推荐」与 `GET /api/model-recommendations` 来自同一份本机模型目录。每行包含引擎配置窗口、当前推荐工作窗口、建议输入量、请求默认值和已有的实测样本。输入量包含系统提示、工具定义、工具返回和附件的模型输入。其他 Agent 在发送请求前可以读取此接口，按工作窗口整理历史，并省略交给 Tarmac 分配的参数。Pi 的接入预览使用常态推荐值。

Orca 的 Pi 模型选择器从原生 RPC 的 get_available_models 读取显示名。开启 sync_orca_models 时，Tarmac 在启动时更新已注册到本地 19000 网关的 tarmac 提供方模型目录；显示名以「〔Tarmac〕」结尾，模型 ID 保持稳定。仅 LLM/VLM 进入聊天选择器，媒体模型由 Tarmac 的工具接口提供。更新在文件锁下原子写入并保留备份。

27B MLX 4-bit 的 oMLX 路线在本机使用 49152 token 窗口。对仍在运行、携带旧 Pi 目录的 Orca bot，若工具会话被旧窗口压到 1 个输出 token，网关先在同一模型测量真实输入。超过旧窗口且新窗口有余量时，按当前内存压力和剩余空间恢复预算。探测输出保持在网关内部。新目录带有版本请求头，正常客户端的显式 token 上限照常生效。

### Orca 主聊天完成后没有正文（Splash Q8）

在 Mac Studio M5 Max 64 GB 上，Orca 经 Pi 1.7.0 和 Tarmac 调用 Splash 1.7.0 的 Qwen3.8 27B Q8 时，Pi 对 32,768 的窗口预留 4,096 token。当历史、工具和附件使输入接近 28,672 token 时，Pi 可能把回复预算压到 1。2026-12-01 的两轮实际输入分别为 30,222 和 30,229，Splash 各输出 1 token，Pi 记录 `stopReason=length`，正文为空。

Tarmac 向 Pi 登记的该模型常态工作窗口为 49,152，默认回复预算为 4,096。对于仍按 32K 发请求的 Orca/Pi 工具会话，收到单 token 预算时，网关用同一模型测量真实输入。输入达到 28,672 且探测确认回复因长度截断时，按内存压力和剩余窗口恢复预算。工作窗口耗尽时返回 `context_length_exceeded`。其他客户端和普通短请求继续遵循其显式上限。

本机用主聊天副本重建了「停了？」。同一份 29,608 token 输入在修复前产生空正文，修复后产生 230 token 并返回工具调用。再用 Pi 在副本中只读追问学习进度，使用 49,152 目录时收到 100 token 中文正文；保留旧 32K 目录时，模型完成读取工具调用，末轮输入 29,776 token、输出 159 token 中文正文。两次均以 stop 正常结束。测试期间原聊天记录保持在用户最后一轮。

## 当前任务

Mac Studio 桌面版自 0.5.0 起通过 `GET /api/activity` 查看网关任务。每次实际推理有独立请求 ID，准入前显示等待，持有租约后显示运行。流式响应断开、失败或正常结束时移出活动列表。最近结束只保存在内存中，最多 12 条、90 秒。空闲栏列出调度器内已就绪且没有活动租约的模型。持久作业通过 SQLite 可空字段保存提交方、短标题和优先值，排队与执行共用作业 ID。

客户端可以向本机网关发送 `X-Tarmac-Source`、`X-Tarmac-Title`、`X-Tarmac-Session` 和 `X-Tarmac-Workspace`。标题和工作区采用 UTF-8 百分号编码，工作区只传目录名。DeepSeek Harness 的原生 User-Agent 可识别应用，逐请求钩子另传会话 ID、工作区、已命名标题或生成标题的用途。Pi 扩展使用真实会话管理器，Orca 结构化会话会注明 Orca / Pi。后台工作器可传 OCR 文件名、页码、文本提取标题和后台单元 ID。未标记请求显示来源未知。工具续答只检查最后一条消息的角色。活动接口不会返回提示词、工具参数、文档内容或请求凭据。

本机可在桌面侧栏末项「当前任务」对照请求 ID、模型、客户端和会话。前台交互、持久队列、后台文本和 OCR 遵循网关现有准入策略。等待在调用方本地重试的工作会在进入网关后出现。

对 `llm` / `vlm` 推理请求，`GET /api/activity` 额外通过零侵入旁路计量在任务条目中返回可选的 `modality` 与 `metrics`（含阶段 `prefill`/`generating`、实时滑动窗口或引擎校准的 `tok_per_sec`、`output_tokens`、`ttft_ms`、`estimated`），并在顶层保留进程级 `last_generation`（最近一次有效完成的 LLM/VLM 生成速度摘要，不随 `recent` 90 秒窗口过期）。菜单栏弹窗在打开且存在活动 LLM/VLM 任务时以 1 秒间隔仅刷新 `/api/activity`，关闭后自动停止。

## 桌面版 0.6.0

在 Mac Studio 上，桌面端通过本机 19000 网关读取和操作模型。内嵌完整控制台使用 `?host=desktop`，由原生工具栏提供使用指南和 Splash 设置。浏览器入口保留独立语言与主题设置。关闭主窗口后，可用 Dock 或菜单栏的塔台图标重新打开。

外部服务保留在 `external_services` 列表中。`category` 标记已确认进程身份的协同常驻服务、未纳管服务或端口冲突。故障 API 在原始明细旁返回 `bursts`，按模型、阶段、原因和上游状态码聚合一个 60 秒窗口。调度日志记录调用来源，租约释放沿用准入时的来源。桌面和网页时间统一显示北京时间。

## 0.7.0 本地收录与 Agent

0.7.0 使用同源回环的 /api/onboard/info、scan、apply、policy、connect 和 clear 供 CLI、桌面与 stdio MCP 共用。读取 /api/naming 可预览，POST 支持 dry_run、sync 和 rollback。/v1/models 公布稳定 ID、Tarmac 展示名和提供方；聊天和媒体入口接受历史名称。

## 客户端能力一致性与发版快照门禁

Pi 与 Harness 同步统一以 `tarmac.core.parameters.client_model_capabilities()` 为单一事实源：`contextWindow` 直接对齐真实引擎 `context_size`（禁止被缩小的 `working_context` 截断），`maxTokens` 按上下文规模给出默认上限（64K 及以上默认 `16384`，32K–48K 默认 `8192`，小上下文按安全比例折算，并支持台账 `client_max_tokens`/`max_tokens` 显式覆盖），`reasoning` 严格按 Pi `ModelDefinitionSchema` 写入布尔值。

`apply_pi_connection()` 在写入后立即执行 `check_pi_models_consistency()` 后置校验，发现不一致即报错回滚；`tarmac doctor` 与 `/api/engines/doctor` 在 `client_sync` 字段报告漂移明细；`tarmac verify-config` 遇漂移返回非零退出码；`tarmac snapshot capture` 与 `tarmac snapshot compare` 在更新/发版前后比对 `models.yaml`、`~/.pi/agent/models.json`（含非 Tarmac provider 的脱敏 SHA-256 完整性校验）与 `/Applications/Tarmac.app` 签名（对 ad-hoc `CDHash` 变化输出 macOS「可移动宗卷」TCC 权限失效预警）。
