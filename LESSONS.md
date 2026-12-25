# LESSONS.md — 自动错题本（带「事不过三」晋升机制）

> **维护者**：由 `nightly-review` 每晚自动审计当天 Commit 追加/更新；也可由 Gemini 架构审查或人类 Owner 在发现真实踩坑时直接录入。
> **阅读要求**：Gemini 与 Codex 在规划、写代码、审代码前必须通读本文件。

---

## 晋升规则（Rule of Three / 事不过三）

1. **按日去重计数**：同一类错误如果在**不同日期**的复盘或审查中再次出现，将对应条目的 `Seen` 计数加 1（如 `Seen 1×` → `Seen 2×`），并追加新的 `Evidence`（Commit SHA / 审查记录）与日期。
2. **同一天内多次出现**：合并归入当天记录，不重复增加 `Seen` 天数，但在 `Evidence` 中全部列出。
3. **触发硬约束晋升（`Seen 3×`）**：
   - 一旦某条教训达到 **`Seen 3×`**，必须立刻：
     1. 将其提炼为一条可机械检查的硬性规则，写入 `docs/code-standards.md` 的 `## 3. Promoted Hard Rules (From LESSONS.md)` 章节；
     2. 在本文件将该条目标记 `[PROMOTED -> docs/code-standards.md#<anchor>]`，并移入下方 `## Archived (Promoted to Code Standards)`；
     3. 后续每次审查与合并前，必须逐条核对 `docs/code-standards.md` 中的晋升规则。

---

## Active Lessons（当前活跃错题）

### [L-001] 禁止用 macOS `vm_stat` 的 `free + inactive < est_ram_gb` 直接拒绝加载重型模型
- **Seen**: 1× (2026-11-24)
- **Category**: `weak-verification`
- **Rule**: macOS Apple Silicon 统一内存准入检查必须以内核压力等级（`sysctl -n kern.memorystatus_vm_pressure_level`）与物理 `wired_gb + allocation` 上限为依据，不得用 `vm_stat` 的 `available_gb < allocation` 拦截 20–35 GiB 级模型。
- **Why**: macOS 会把大量空闲内存用作文件系统缓存与压缩页。本机 64 GB M5 Max 常态 `available_gb` 仅 ~24.5 GiB，但 Metal 推荐工作集高达 55.7 GiB；使用 `available_gb < allocation` 会误杀 `minimax-h3-image`（28 GiB）、`h3capp-video`（30 GiB）与 `splash-qwen3.8-27b-q8`（33 GiB）。
- **Evidence**:
  - `2026-11-24`: Sprint 1 架构审查发现 `src/legion/core/scheduler.py:107-113` 在本机实测 `legion status`（`available_gb=24.49 GiB`）下会阻断 28–33 GiB 真实模型加载。

### [L-002] 托管拉起外部有状态引擎（如 ComfyUI）时必须显式隔离其数据库与用户状态目录
- **Seen**: 1× (2026-11-24)
- **Category**: `rework`
- **Rule**: 凡通过 `ManagedHttpAdapter` / `CommandAdapter` 托管启动本机已安装的外部 AI 应用（如 ComfyUI、Strata、Splash），除重定向 `--output-directory` / `--temp-directory` 到外接 SSD 外，**必须**同时显式隔离其内部数据库与用户状态目录（例如 ComfyUI 必须传 `--database-url sqlite:///:memory:` 与独立 `--user-directory`），严禁触碰或自动迁移用户原有数据库文件。
- **Why**: ComfyUI 默认会在未传 `--database-url` 时对用户既有数据库执行自动迁移/重命名，违背 `PD-004` 无损渐进收编原则；真机实测第一时间拦截了该风险。
- **Evidence**:
  - `2026-11-24`: commit `81d8d069` — Sprint 3 ComfyUI 真机首跑触发默认数据库自动重命名，已立即恢复原数据库 inode/SHA-256 并通过 Red → Green 回归测试补齐 `--database-url sqlite:///:memory:` 隔离。

### [L-003] CLI 引擎多文件/批量输出不得依赖隐式默认命名预测，必须显式传入确定性参数并实测默认路径
- **Seen**: 1× (2026-11-24)
- **Category**: `rework`
- **Rule**: 当 `CommandAdapter` 封装本地 CLI 推理引擎并按约定拼接/校验多个输出文件路径时，凡文件名受随机或隐式默认参数（如 `--seed`）影响的批量路径（如 `n > 1` 生图），**必须**显式生成并传递确定性 CLI 参数（如 `--seed <seed>`），且自动化单测与真机实测均须覆盖调用方省略该参数时的默认批量路径。
- **Why**: `H3MetalAdapter` 在 `count > 1` 且请求未传 `seed` 时未向 `h3metal generate` 传递 `--seed`，却假设输出文件按 `seed=0` 递增命名（`{stem}_0.png`、`{stem}_1.png`）；因 Sprint 2 真机实测仅覆盖了单图 `n=1`，该缺陷在 5 分钟后的后续提交中返工修复。
- **Evidence**:
  - `2026-11-24`: commit `152be67` 在 `src/legion/adapters/h3metal.py` 写入未传 `--seed` 的多图文件名预测；commit `350d9d3` 补写 Red check（`test_h3metal_multi_image_without_seed`）并改为显式生成随机基 seed 后传入 `--seed` 完成修复与真机 `n=2` 实测。

### [L-004] 存在未真机实测的引擎分支或模式时，严禁在 `Not run:` 首句写 `None — all required checks executed.`
- **Seen**: 1× (2026-11-24)
- **Category**: `weak-verification`
- **Rule**: Commit 正文与交付报告的 `Not run:` 节只有在**所有受影响引擎、模式与端到端链路均已实测**时才可写 `None — all required checks executed.`；只要存在仅靠单测覆盖的真实引擎分支（如 attach/managed 另一模式、全局重命名后未重跑真机 smoke 的其余 Adapter 或守护进程 HTTP 链路），**必须**逐条明示在 `Not run:` 清单中，禁止先写 `None — all required checks executed.` 再在附注句里夹带未测项。
- **Why**: 在 `Not run:` 写 `None — all required checks executed.` 会误导自动审查与人类 Owner 误以为全部受影响引擎均已通过真机验收，弱化 `docs/verification-gate.md` 第 3 节的诚实声明红线。
- **Evidence**:
  - `2026-11-24`: commit `152be67` 在 `Not run:` 写 `None — all required checks executed.`，却紧随其后说明 attached oMLX auth/unload 与 ownership-aware H3cApp quit 仅由单测覆盖；commit `350d9d3` 迁移重命名全部 6 个 Adapter 与网关包后仅真机 smoke 了 ASR 与 `h3metal`（`--direct`），仍在 `Not run:` 写 `None — all required checks executed.`（随后 `81d8d06` 已按规范改为显式分条列举）。

### [L-005] 承载长连接 SSE / 流式接口的服务端入口必须配置短于停止超时的优雅关闭时限
- **Seen**: 1× (2026-11-25)
- **Category**: `rework`
- **Rule**: 凡提供长连接流（如 `/api/events` SSE、流式 `/v1/chat/completions`）的本地网关或托管服务入口（`tarmacd`、`tarmac up` 及后续托管服务），必须在服务器启动参数中显式设置短于外部停止等待窗口的优雅关闭上限（例如 `timeout_graceful_shutdown=3` < `tarmac stop` 的 `10s`），且启停生命周期测试须覆盖“存在活跃流式连接时执行 stop”的场景。
- **Why**: `uvicorn.run` 默认无限等待活跃 HTTP/SSE 连接自然结束；Sprint 4 引入 `/api/events` SSE 与 Sprint 5 引入 `tarmac open/stop`（10 秒超时）后，只要浏览器留有一个打开的控制台标签页，`tarmac stop` 就会卡死超过 10 秒，引发后续返工修复。
- **Evidence**:
  - `2026-11-25`: commit `8cc849b` 引入 `/api/events` SSE、commit `530e545` 引入 `tarmac stop`（10s 等待窗口）时均未为 `uvicorn.run` 设置 `timeout_graceful_shutdown` 且未测带活跃 SSE 连接的停机；随后 commit `a069a4d` 返工补齐 `timeout_graceful_shutdown=3` 与回归测试 `test_uvicorn_uses_bounded_graceful_shutdown`。

### [L-006] 客户端接入配置生成器须结合真实 catalog 元数据校验关键能力参数，禁止依赖偏小兜底默认值
- **Seen**: 2× (2026-11-25, 2026-12-11)
- **Category**: `rework`
- **Rule**: 实现面向外部 Agent / 客户端的配置生成命令（如 `tarmac connect pi|codex|opencode`）时，凡从 `config/models.yaml` 读取并影响实际可用性的模型能力字段（如 `context_size`、`contextWindow`、`maxTokens`、`reasoning`），必须从单一事实源（`client_model_capabilities`）读取真实引擎 `context_size` 与能力标记，禁止用缩小的 `working_context` 或偏小兜底默认值向下截断，并在自动化测试中对真实模型目录输出的关键能力数值做显式断言，不得只用精简 Mock fixture 通过测试。
- **Why**: Sprint 6 引入 `tarmac connect pi` 时，代码在缺失 `context_size` 时静默回退到 `contextWindow=4096` / `maxTokens=1024`，而真实 `config/models.yaml` 中 5 个聊天模型全部未填 `context_size`，导致实际写入 Pi 的 5 个模型全部按 4K 上下文截断提示词；2026-12-11 再次因 `_pi_entries` 误读缩水的 `working_context` / `request_defaults.max_tokens` 且漏标 `reasoning`，导致 128K/200K Splash 模型在 `~/.pi/agent/models.json` 被压成 64K/48K/32K 与 4K/2K 输出上限，触发 84.6K 上下文误判超窗与 `1 token` 截断。
- **Evidence**:
  - `2026-11-25`: commit `7952a25` 在 `src/tarmac/registry/connect.py` 写入 `4096`/`1024` 兜底值且未补 `config/models.yaml` 的 `context_size`；26 分钟后 commit `4cdfe84` 返工补齐 5 个模型的 `32768`/`131072` 配置并将兜底值提升至 `32768`/`8192`。
  - `2026-12-11`: 现网 `~/.pi/agent/models.json` 出现 `splash-qwen4-35b-a3b-q6k`（65536 vs 131072）、`splash-qwen3.8-27b-q8`（49152 vs 131072）、`qwen-flash-next-splash`（32768 vs 204800）缩水与 `reasoning` 缺失，已统一至 `parameters.client_model_capabilities` 并固化后置一致性校验与 `tarmac doctor` 漂移检测。

### [L-007] Bug 修复的 Red Check 必须在未修复代码上实跑自动化复现测试并记录精确测试名与失败摘要
- **Seen**: 1× (2026-11-25)
- **Category**: `weak-verification`
- **Rule**: 所有 Bug 修复 Commit 的 `Verification -> Red check` 必须记录在**未修复旧代码**上运行自动化复现测试的精确命令/测试节点（`pytest <file>::<test>`）与失败报错摘要；严禁仅以“人工观察 CLI 输出后再补加断言”替代 Red Check，也禁止只笼统写“新回归测试按预期失败”而不列出具体测试名称与失败原因。
- **Why**: 仅靠肉眼观察 CLI 输出并事后补断言，无法机械证明自动化测试在旧代码上确实能捕获该回归，也容易漏测真实配置路径（如 `4cdfe84` 修改了 `config/models.yaml` 的 32K/128K 配置，但新增断言仍仅覆盖 synthetic fixture 兜底值）；省略测试名与失败摘要则削弱了 `docs/verification-gate.md` 第 1 节的可审计性。
- **Evidence**:
  - `2026-11-25`: commit `4cdfe84` 的 `Red check` 仅写“observed live tarmac connect pi output...; added assertion in tests/test_connect.py::test_pi_cli_dry_run_is_read_only”，未在未修复代码上实跑自动化 Red Check 且未覆盖真实 `config/models.yaml` 的 128K 配置；同日 commit `af48900` 的 `Red check` 仅笼统概括“the three new legacy-notice, history-route and dashboard regression tests failed on the old code as expected”，未列出具体测试节点与失败摘要。

### [L-008] 面向用户的 macOS `.app` 启动器禁止设置 `LSUIElement` 且必须产出签名 Mach-O Bundle 并校验 Spotlight 应用元数据
- **Seen**: 1× (2026-11-26)
- **Category**: `rework`
- **Rule**: 凡生成或修改面向用户通过 Spotlight / macOS Apps 启动的 `.app` Bundle（如 `~/Applications/Tarmac.app`），`Info.plist` **禁止**设置 `LSUIElement: true`，须包含标准应用元数据（`CFBundleInfoDictionaryVersion`、`CFBundleShortVersionString`、`LSApplicationCategoryType`、`NSHighResolutionCapable`），优先编译原生 Mach-O 可执行入口并执行 ad-hoc `codesign`，注册后同步触发 `mdimport`；验收不得仅以 `mdfind` 命中路径了事，必须核验 `file`（Mach-O 架构）、`codesign --verify --deep --strict` 与 `mdls` 应用元数据（`kMDItemContentType`、`kMDItemExecutableArchitectures`、`kMDItemAppStoreCategory`）。
- **Why**: `LSUIElement: true` 会将应用标记为后台代理并从 Spotlight / Apps 列表隐藏；纯 shell 脚本作为 `CFBundleExecutable` 且未签名、未触发 `mdimport` 会导致 macOS 缺少架构与分类元数据，违背 `PD-007`“双击/Spotlight 可达”约束，致使次日即返工重写。
- **Evidence**:
  - `2026-11-26`: Sprint 5 commit `530e545` 在 `src/tarmac/core/launcher.py` 中写入 `LSUIElement: True` 与未签名 shell 可执行文件，验收仅检查 `plutil` / `mdfind`；次日 commit `a7ebcde` 返工移除 `LSUIElement`、补齐原生 arm64 Mach-O 启动桩、ad-hoc `codesign`、标准 `Info.plist` 字段与 `mdimport`，并补做 `mdls` / `codesign --verify` 真机校验。

### [L-009] 修改模型台账、同步客户端配置或更新/发版 `.app` 前后必须执行自动化一致性检查与快照门禁
- **Seen**: 1× (2026-12-11)
- **Category**: `weak-verification`
- **Rule**: 凡修改 `config/models.yaml` / `~/.tarmac/models.yaml`、同步客户端配置（`tarmac connect` / 启动自动同步）或构建替换 `/Applications/Tarmac.app` 前后，**必须**跑通自动化配置一致性检查（`tarmac verify-config` / `tarmac doctor` 的 `client_sync` 检查项），并在更新/发版前后使用 `tarmac snapshot capture` 与 `tarmac snapshot compare` 比对快照：严禁放行模型丢失、非 Tarmac 用户配置被篡改、`contextWindow`/`maxTokens`/`reasoning` 倒退；若 `.app` 为 ad-hoc 签名且 `CDHash` 变化，必须显式提示重新授权 macOS「可移动宗卷」TCC 权限。
- **Why**: 单靠人工或 Agent 记忆无法长期兜住配置漂移与发版回退，2026-12-11 现网事故表明客户端参数缩水和漏标 `reasoning` 会静默潜伏直到长上下文会话触发截断，且 ad-hoc 重签变更 `CDHash` 会导致外接盘访问权限失效。
- **Evidence**:
  - `2026-12-11`: Item 104 修复 Pi 同步参数缩水并固化 `src/tarmac/registry/consistency.py`、`tarmac doctor` `client_sync`、`tarmac verify-config` 与 `tarmac snapshot capture|compare` 自动化门禁。

---

## Archived (Promoted to Code Standards)

*(当前暂无已晋升条目。)*
