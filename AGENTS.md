# AGENTS.md — Tarmac 仓库路由表（Router）

> **核心原则**：本文件只做「路由」，不堆砌冗长规则。修改任何模块或执行任何任务前，**必须先读取对应文档**。
> 本仓库采用 **Gemini（架构规划 / 审查验收）+ Codex（代码实现 / 测试）** 双 Agent 协同开发（运行于 T3 Code）。

## 1. 必读上下文（按场景路由）

| 你准备做什么 | 先读哪份文件 |
| --- | --- |
| 开始任何任务（全局避坑） | `LESSONS.md`（自动错题本，记录真实踩坑与 `Seen N×` 计数） |
| 写代码 / 审 PR / 重构 | `docs/code-standards.md`（含 `Seen 3×` 晋升的硬性规范） |
| 跑测试 / 提交 Commit / 验收交付 | `docs/verification-gate.md`（Red check、全量测试、真机实测、`Not run` 声明） |
| 涉及产品方向、边界拍板、Owner 吐槽 | `docs/product-decisions.md`（`LOCKED` 不可推翻决策与 `(the owner: ...)` 协议） |
| 修改内存调度 / SSD 守卫 / 队列 | `docs/subsystems/scheduler.md` |
| 新增或修改本地引擎适配器（文/图/音/视频） | `docs/subsystems/adapters.md` |
| 修改引擎诊断、升级或适配器脚手架 | `docs/subsystems/adapters.md`、`docs/verification-gate.md` |
| 修改 HTTP 网关 / CLI / `tarmac-mcp` / 只读迁移 | `docs/subsystems/gateway.md` |
| 新增其他子系统文档 | 复制 `docs/subsystems/_template.md` 并在本表登记 |

## 2. 自动化复盘技能（Loop）

| Loop 名称 | Skill 路径 | 职责摘要 |
| --- | --- | --- |
| `nightly-review` | `.claude/skills/nightly-review/SKILL.md` | 每晚审计当天已合并 Commit，专抓 `rework` / `bad-merge` / `weak-verification`，更新 `LESSONS.md` 并执行 `Seen 3×` 晋升 |

## 3. 本仓库标准验证命令

```yaml
commands:
  install: "UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv sync"
  lint: "UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run ruff check src tests"
  typecheck: "UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run python -m compileall -q src tests"
  test_single: "UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run pytest -v <test_file>"
  test_full: "UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run pytest -v"
  cli_smoke: "UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run tarmac status && UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run tarmac models"
  config_verify: "UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run tarmac verify-config"
  snapshot_gate: "UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run tarmac snapshot capture -o /tmp/tarmac-before.json && UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run tarmac snapshot compare /tmp/tarmac-before.json"
  mcp_stdio: "UV_CACHE_DIR=/Volumes/AI-SSD/Caches/uv uv run tarmac-mcp"
```

## 4. T3 Code 并行与本机安全纪律

1. **禁止全局杀进程**：严禁运行 `pkill -f python`、`killall llama-server` 等全局杀进程命令，避免误杀其他 T3 Worktree 或用户存量 AI 服务；只允许按显式记录的托管 PID 精确停止。
2. **外接 SSD 严禁误写内盘**：所有依赖外置存储卷（默认示例 `/Volumes/AI-SSD`）的操作必须经过 `VolumeGuard` 校验；缓存与产物一律指向外接 SSD，不污染内盘 `/`（剩余空间宝贵）。
3. **无损渐进收编**：未经 Owner 明确授权，严禁修改/卸载 `~/Library/LaunchAgents` 或移动/删除用户原始模型权重。
4. **Owner 吐槽最高优先级**：若 Commit / PR / 评论中出现 `(the owner: ...)`，视为人类产品负责人的直接微调指令，最高优先级补全并附验收证据。
5. **配置同步与发版一致性门禁**：每次修改模型台账、同步客户端配置或更新/发版 `.app` 前后，必须执行 `tarmac verify-config`（及 `tarmac doctor` 的 `client_sync` 项）与 `tarmac snapshot capture/compare`，阻断模型丢失、非 Tarmac 配置被覆盖或参数倒退，并关注 ad-hoc `CDHash` 变化预警。
