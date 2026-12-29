# Subsystem: Memory Scheduler, Volume Guard & Job Queue

## 1. 职责边界
- **负责什么**：macOS 统一内存探测与准入、外接 SSD（默认示例 `/Volumes/AI-SSD`）挂载守卫与环境变量重定向、三级驻留（`micro`/`warm`/`exclusive`）显式内存租约调度、空闲回收（Idle TTL）、SQLite 异步任务队列与同模态批处理调度。
- **不负责什么**：不直接拼装具体引擎（`llama-server`/`h3metal`/`H3cApp` 等）的 CLI 参数或 HTTP 协议；那是 `adapters` 子系统的职责。

## 2. 关键入口文件
- `src/tarmac/core/memory.py` — macOS `sysctl` / `vm_stat` / 内核内存压力探测
- `src/tarmac/core/volume.py` — 外接 SSD 真挂载校验与缓存环境变量构造
- `src/tarmac/core/scheduler.py` — `MemoryLeaseScheduler`（租约、驱逐、Drain、Reaper）
- `src/tarmac/core/external.py` — 回环端口与驻留状态探测
- `src/tarmac/core/jobs.py` — `JobQueue`（SQLite WAL + 优先级/模态亲和出队）
- `src/tarmac/core/worker.py` — `JobWorker`（后台领取、租约执行、进度与结果写回）
- `tests/test_memory_and_volume.py`, `tests/test_scheduler.py`, `tests/test_jobs.py`

## 3. 不变量与常见陷阱（Invariants）
1. **macOS 统一内存准入（见 `LESSONS.md [L-001]`）**：内核压力等级 1、2、4 对应 `normal`、`warn`、`critical`。内核探针不可用时由 `vm_stat` 估算压力。新加载非 micro 模型时，压力达到 `critical`、wired 加本次分配超过物理内存的 92%，或 swap 达到 `memory.swap_hard_limit_gb`（默认 32 GiB），都会拒绝准入。
2. **取消安全**：`adapter.start()` / `adapter.stop()` 期间若调用方被取消，必须通过 `_finish_transition` 完成状态收敛，禁止泄漏租约或遗留幽灵槽位。
3. **Drain 保护**：驱逐活跃模型前必须先置 `DRAINING` 阻止新租约，再等待 `active_requests == 0`；超时必须恢复 `READY` 且不能强杀在途请求。
   引擎升级使用 `engine_maintenance` 先阻止相关引擎的新租约，再排空其槽位。共享同一 venv 的引擎一同排空。
4. **SSD 防写爆**：`VolumeGuard` 必须拒绝软链与普通本地目录，仅认可真实挂载卷。
   子进程通过 `TARMAC_MODELS_ROOT` 和 `TARMAC_OUTPUTS_ROOT` 获取校验后的路径。旧的 `LEGION_MODELS_ROOT` 和 `LEGION_OUTPUTS_ROOT` 同时提供相同值。
5. **出队与进度**：优先级先于模态亲和，同优先级优先最近使用的 ready 非 micro 模态，其次按提交顺序。SQLite 原子领取；旧库在初始化时追加可空的 `progress`（0–1）和 `phase`。正常关闭时中断正在执行的任务、释放租约并标记该任务失败，等待中的任务留在队列。
6. **流式租约**随上游连接持有。正常结束、上游失败、客户端提前断开或发送失败时，先关闭流，再释放租约。
7. **旧服务探测**只读访问已知回环端口，各端口并行且限时 0.5 秒。跳过活跃槽位对应的托管和附接端口。申请 warm 或 exclusive 租约时，发现外部模型已驻留会写入警告。内核压力、wired 内存和 swap 仍由现有准入检查负责。

## 4. 专项验证命令
- 单元测试：`UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run pytest -v tests/test_memory_and_volume.py tests/test_scheduler.py tests/test_jobs.py`
- 真实环境快照：`UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run tarmac status`

## 5. 进程探测、附接准入与崩溃恢复

外部快照批量读取 lsof 与 ps。按进程树聚合 macOS RUSAGE_INFO_V4 的 phys_footprint，libproc 不可用时使用 top 的 MEM。若 libproc 仅对个别 PID 采样失败，则只对仍存在的 PID 调用 top，测不到时返回 null。当前系统探针没有提供独立的未压缩 footprint，uncompressed_gb 返回 null。监听者与已知服务命令不匹配时标记 port_conflict；只有身份匹配的监听者可以收到配置的认证头。探测结果在同一调度器内缓存 2.5 秒，并发刷新共享一次采样。READY 租约直接复用槽位。

附接的模型名和端口均匹配已验证的驻留模型时，wired 准入的增量为零。槽位仍占用完整逻辑预算，压力和 swap 阈值照常生效。内存错误包含最多五个已测占用者（名称、PID、GiB）及释放建议。

SQLite 在原子领取作业时登记领取者 PID 与启动时间。初始化将旧库无领取者或领取进程已退出的 running 作业标为 failed，保留排队及其他活跃进程的作业。

## 统一入口和内存故障反馈

本机启用 `shared_gateway`。CLI 和 MCP 的推理共用守护进程的租约，已有命令带 `--direct` 时也经由网关。独立开发环境可在自己的配置中关闭此选项。

目录中启用 `coordinate_idle_weights` 的附接 Splash 实例参与换模。下一模型需要独占或预计与旧权重合计超过软预算时，调度器在租约排空后重新核验监听进程和驻留模型，通过原生接口释放空闲权重。忙碌或释放未获确认时中止本次加载。其他服务的批量释放仍需人工确认。

上游明确返回 HTTP 507 时，下一次请求重新进行内存准入。对过去七天出现过 507 的模型，若实时可用内存低于估算增量，调度器优先释放空闲的非 micro 槽位，每次释放后重新测量。原始请求由调用方掌握，已开始的生成不会被调度器重播。

按模型配置的 request_defaults 在租约内、调用适配器前统一补齐，普通调用、流式调用与队列任务共用策略。显式请求参数优先；聊天请求中的 max_completion_tokens 同样视为已指定回复上限。系统内存压力升至 warn 或 critical 时，推荐工作窗口最多 32768，未指定的回复预算最多 2048。工作窗口用于客户端规划历史，引擎的配置上限在加载时确定。ComfyUI 工作流自行声明分辨率、步数等节点参数。

## 0.7.0 本地收录与 Agent

0.7.0 在新配置中根据 hw.memsize 计算 62% 软上限和 77% 硬上限；已有预算继续生效。扫描时按 3 GiB 划分已发现在线服务的轻量常驻层。准入计入协同服务的已测进程树内存，并保留 pinned_coop。background 请求复用后台准入和前台到达时的取消机制。

## 并发准入、排空无阻塞与卸载后 Wired 页回落（v1.0.1）

- **卸载后 Wired 页异步回收宽限**：当本次准入实际驱逐了旧槽位或释放了协同权重、且实时采样未达 `critical` 压力和 `swap_hard_limit_gb`、仅因 `wired_gb + incremental > total_gb * 0.92` 超限时，调度器进入有界短轮询等待（默认最长 `2500ms`、每 `200ms` 重采样一次，严格响应 `ctx.Done()`；支持注入 `WiredSettleTimeout`/`WiredSettleInterval`），避免 macOS Metal 异步回收 wired 页导致的假 `503 MemoryBudgetError`。
- **消除 `SlotDraining` 期间 `transitionMu` 队头阻塞**：就绪槽位快路径在获取 `transitionMu` 前先检查 `stateMu`（含远程/协同健康检查与并发护栏），不冲突的 `SlotReady` 槽位零阻塞放行；目标槽位处于 `SlotDraining` 时直接快返 `ModelBusyError`（`HTTP 409` + `Retry-After: 5`）。`evictSlotLocked` 等待 `<-drainCh` 期间释放 `transitionMu`（保持 `transitionActive > 0`），并发驱逐同一槽位快返 `409 Retry-After: 5`，排空超时恢复 `SlotReady` 并精确返回 `DrainTimeoutError`（`HTTP 409` + `Retry-After: 15`）。
- **同模型快路径并发与 KV 余量护栏**：模型配置可选 `max_concurrent`（`>= 1`）与 `kv_headroom_gb`（`> 0`，同时兼容 `engine_config` 回退读取，顶层优先）。同模型并发数达到 `max_concurrent` 时快返 `409 ModelBusyError` + `Retry-After: 5`；当 `ActiveRequests >= 1` 且配置了 `kv_headroom_gb` 时采样实时内存，若压力 `critical` 返回 `503 MemoryBudgetError`，若 `available_gb < kv_headroom_gb` 返回 `409 ModelBusyError` + `Retry-After: 5`。
