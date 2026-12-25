# Product Decisions — 不可推翻的产品决策与 Human-in-the-loop 边界

> 人类 Owner 不需要手写代码，只掌控三件事：**拍板不可推翻的产品方向**、**守住高危变更闸门**、**通过 `(the owner: ...)` 简短吐槽微调体验**。

---

## 1. 不可推翻的决定（LOCKED Decisions）

> 凡标记为 `LOCKED` 的条目，Gemini 与 Codex 在规划、写码或重构时**不得自行推翻或反向修改**。

| ID | 状态 | 决策内容 | 拍板日期 | 备注 / 理由 |
| --- | --- | --- | --- | --- |
| `PD-001` | `LOCKED` | **纯本地软件产品**：`local-ai-legion` 运行时不耦合 Gemini/Codex 等云端大模型 API；双模型仅用于研发协同（Gemini 规划审查 + Codex 编码执行）。 | `2026-11-24` | Owner 明确澄清需求边界。 |
| `PD-002` | `LOCKED` | **四大一等核心模态 + 插件化扩展**：文本（LLM/VLM）、生图（Image）、语音（ASR/TTS）、**视频（Video）** 均为一等核心模态，必须全部纳入统一内存调度与接口体系，并保留面向未来新模态的插件扩展机制。 | `2026-11-24` | Owner 明确指出视频生成模型不可缺失。 |
| `PD-003` | `LOCKED` | **统一内存高效治理 + 外置 SSD 优先**：重型模型权重、缓存与媒体输出一律优先落盘外置 SSD（默认示例 `/Volumes/AI-SSD`），通过显式内存租约调度避免并发撞车与内盘写爆。 | `2026-11-24` | Apple Silicon 64 GB 统一内存与有限内盘空间硬约束。 |
| `PD-004` | `LOCKED` | **渐进无损收编**：未经 Owner 明确授权，严禁自动删除/停用本机已有 `LaunchAgents` 或移动/删改外置模型目录（示例 `/Volumes/AI-SSD/Models`）下用户原有模型文件。 | `2026-11-24` | 保护现有可用工作流，平稳过渡。 |
| `PD-005` | `LOCKED` | **双文件防跑偏 + 严苛验收闸门**：强制执行 `AGENTS.md` + `LESSONS.md`（`Seen 3×` 晋升）、`nightly-review` 复盘、Red Check 与真机实测，`Not run` 必须诚实声明。 | `2026-11-24` | 防止 AI 长时间迭代跑偏或用 Mock 糊弄验收。 |
| `PD-006` | `LOCKED` | **正式品牌名 Tarmac**：产品正式英文名为 **Tarmac**（纯本地多模态 AI 统一内存与外置 SSD 调度停机坪）；Python 包名 `tarmac`、主 CLI/守护进程 `tarmac` / `tarmacd`（短期保留 `legion` / `legiond` 兼容别名）、主配置 `config/tarmac.yaml`、MCP 服务 `tarmac-mcp`、外置默认输出目录 `/Volumes/AI-SSD/Outputs/tarmac/`。 | `2026-11-24` | Owner 正式拍板确定品牌与工程命名契约。 |
| `PD-007` | `LOCKED` | **零记忆成本与易用性优先**：Tarmac 是给人类日常使用的软件，必须提供双击/Spotlight 可达的 `~/Applications/Tarmac.app` 启动器、任意目录可用的全局 `tarmac open` / `tarmac stop` 快捷命令，以及 Web 控制台内置 30 秒新手引导与一键复制接入卡片，绝不要求用户死记仓库路径、环境变量或端口号。 | `2026-11-25` | Owner 明确强调快捷打开、防遗忘与上手易用性。 |
| `PD-008` | `LOCKED` | **本地模型统一入口**。Tarmac 在自己的进程里管理本机模型目录、内存调度、推理故障和优化记录。客户端可通过本地 HTTP API 或 MCP 接入。实现统一调度时只修改 Tarmac 自己的代码与配置；各客户端和独立工作台的代码、配置和启动流程由各自管理。 | 2026-11-30 | Owner 明确将 Tarmac 定位为本地大模型管理平台。 |

---

## 2. 高危合并闸门（必须人工审批）

触及以下任一操作时，Agent 必须先向 Owner 说明影响并获批后再执行：

- 停用、删除或重写 `~/Library/LaunchAgents/*.plist`
- 移动、软链或删除用户已有的模型权重文件（内盘或外盘）
- SQLite 不可逆 Schema 变更或对外 `/v1/*` 接口破坏性改动
- 涉及未经过真机实测的真实引擎 Adapter 合并

---

## 3. Owner 简短吐槽协议（`(the owner: ...)`）

Owner 体验产品时可在 Commit Message、评论或对话中留下极简吐槽，例如：
- `(the owner: 视频生成进度条看不到当前步数，补上 stage 和百分比)`
- `(the owner: legion status 表格列宽太窄，模型名被截断了)`

**Agent 处理规则**：将其视为最高优先级任务，按 `docs/verification-gate.md` 补齐实现与测试，并在交付中回报实测结果。
